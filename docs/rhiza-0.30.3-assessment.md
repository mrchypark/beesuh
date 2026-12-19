# Rhiza v0.30.3 consumer assessment

Beesuh main `bb2fcedf39178bdd2e9e044dc536fa6d6dfb9713` used Rhiza v0.27.5.
The [v0.30.3 release](https://github.com/mrchypark/rhiza/releases/tag/v0.30.3)
resolves through annotated tag object `c140423c840404daab4a679bd3aab1a30da07de1`
to commit `e0626a3b9d15c63eabc4edc559fa00c94004e3df`. The Go module checksum
is `h1:CbTdHnJrcQjpvkzvhcvwAq9G2ln7Wup3DnGVKShErWg=`, its module manifest
checksum is `h1:USsyKNozfdR8dvhkyBMtndjy7zZKSfeBgzoouAvw5lY=`, and it requires
Go 1.27.4 and LatticeDB Go v0.17.0.

Beesuh consumes the embedded Go SDK through `rhiza.Open` and its transactional
`Execute`, linearizable `Query`, migrations, membership status, and `Close`
surface. Full-package tests passed after the module update, so Beesuh's current
call sites remain source compatible. Beesuh does not consume the operator,
managed Host, Rust package, native archives, or release images introduced by the
v0.29 and v0.30 lines.

Rhiza v0.28.0 moved LatticeDB Go from v0.13.0 to v0.17.0 and changed the Graph
catalog format. The release states that a new SDK's Graph catalog is rejected by
the old SDK in both read and write modes; mixed-version HA and rolling upgrades
were not qualified. Keep the original data and old binary until the upgrade is
verified, and do not reconnect data opened by v0.30.3 to v0.27.5. Rhiza README
also rejects old materializations and checkpoints rather than migrating them
automatically. This assessment does not qualify a downgrade, old checkpoint
adoption, Graph catalog recovery, or remote archive recovery.

SQL execution policy is 7 in both Rhiza v0.27.5 and v0.30.3. A v0.27.5 Beesuh
database therefore does not require a fresh cluster merely because v0.30.3 also
uses policy 7. Policy 7 does require a fresh cluster or logical export/import for
older data still on policy 4, as described by the repository's existing
v0.18.0-to-v0.20.0 warning.

The successful WAL fixture does not establish automatic migration of an old
materialization or checkpoint. Rhiza documents those formats as rejected. If a
production upgrade returns such an incompatibility, preserve the untouched
pre-upgrade copy, reopen that copy with v0.27.5, and logically export application
data into a fresh v0.30.3 DataDir. Beesuh has no automatic export/import command,
so that case is currently blocked on a purpose-built or upstream-guided logical
migration. Do not copy incompatible database files into the fresh directory and
do not treat the small WAL recovery pass as adoption of those records.

## Retained-data verification

The exact copy-and-upgrade fixture builds separate binaries and verifies the
linked module versions with `go version -m`. It then runs the v0.27.5 binary as
the seed, waits for the committed result and exact journal, sends SIGKILL to the
seed process, and reopens the same disposable DataDir with the v0.30.3 binary.

Commands, from the Beesuh clone:

```sh
work=/tmp/beesuh-rhiza-recovery-0303
mkdir -p "$work"
git show HEAD:go.mod > "$work/seed.mod"
git show HEAD:go.sum > "$work/seed.sum"
go test -mod=readonly -modfile="$work/seed.mod" -c -o "$work/seed.test" .
go test -mod=readonly -c -o "$work/candidate.test" .
go version -m "$work/seed.test"
go version -m "$work/candidate.test"
BEESUH_RECOVERY_SEED_BINARY="$work/seed.test" \
  "$work/candidate.test" -test.count=1 -test.timeout=120s -test.v \
  -test.run '^TestSingleNodeDurableRecovery$'
```

Observed result: the seed was Rhiza v0.27.5/LatticeDB v0.13.0 and the candidate
was v0.30.3/v0.17.0. The candidate reopened after SIGKILL, preserved the
committed run and exact journal, dispatched zero duplicate model calls, and used
the recovered assistant history for a new run. The test passed in 1.24 seconds.
This qualifies only the application's retained SQL run/history/session path. It
does not cover every application table, old checkpoints, Graph data, connection
and recovery-fence cross-version records, volume loss, or downgrade.

## HA applicability

Beesuh now accepts Rhiza multi-voter/object-store settings through
`Options.Storage`; the CLI exposes the same path with `-rhiza-env`, which reads
Rhiza's `RHIZA_*` environment contract. A configured runtime waits for Rhiza
readiness before applying application migrations, then uses the same SQL,
capacity, run, journal, and worker paths as single-node mode. Each node must
have its own DataDir, NodeID, PeerAddr, and PeerToken.

The opt-in `TestHAThreeVotersReplicateAndSurviveOneNodeLoss` was run against a
local VersityGW S3-compatible store. It opened three voters with before-ack
durability, wrote a native run on one voter, read the result from the other two,
closed one voter, wrote again with the remaining quorum, and read that result
from the surviving voter. The test passed in 3.73 seconds. The same test skips
when the HA S3 environment variables are absent, so ordinary CI remains
single-node unless the environment is supplied.

The default CLI/Kubernetes profile remains a single embedded voter with one
PVC. Kubernetes deployment, managed-operator bootstrap, emptyDir/no-PVC
replacement, mixed-version HA, rolling upgrades, and full production
object-store behavior remain unverified. The application still uses a local
`runtime.lock` per data root; HA nodes must not share that root.

## Other verification and remaining gaps

`go mod verify`, `go vet ./...`, full normal tests, and the full race suite
passed. CGo-disabled builds passed for Darwin arm64, Linux amd64, and Linux arm64.

No production deployment, commit, push, or message was performed. Kubernetes
deployment, CSI/PVC recovery, process termination under cluster controls,
remote archives, full-volume loss, managed-operator HA, mixed-version upgrade,
downgrade, and Graph/checkpoint compatibility remain unverified.
