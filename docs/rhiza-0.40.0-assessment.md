# Rhiza v0.40.0 integration assessment

Beesuh now pins Rhiza v0.40.0 in `go.mod`. The [v0.40.0 release](https://github.com/mrchypark/rhiza/releases/tag/v0.40.0)
resolves through annotated tag object `23e4090aaa6814cd8206c4093dad60f69204539a`
to commit `f652f54411e1b1e6a7bdc095519cb20f03bb5bb1`. The Go module checksum is
`h1:BiEU4t5drQigKNXfRYHYUdc/josfC8PEeRN10N4SkZg=`, its module manifest checksum
is `h1:DTIsbe/iLV2WLYQ7JNGDVu5qdtoK47/BjCmsrkBTW10=`, and it requires Go
1.27.5 and LatticeDB Go v0.17.0. Beesuh uses the embedded Go SDK through
`rhiza.Open`, SQL migrations, transactional `Execute`, linearizable `Query`,
membership/status checks, and `Close`; it does not consume the Rust/FFI assets.

The module graph was updated with `go get github.com/mrchypark/rhiza@v0.40.0`.
This brought in the matching SQLite Go v0.39.0, quic-go v0.66.0, and updated
golang.org/x modules. `go mod verify` passed.

## Verification

- `go test -count=1 -timeout 900s ./...` passed across all packages, including
  the local guard-only profile test.
- `go test -race -count=1 -timeout 1200s ./...` passed in an isolated copy of
  the v0.40.0 working tree with the same uncommitted Beesuh changes.
- `go vet ./...`, `gofmt -l .`, and `git diff --check` passed.
- The exact retained-data recovery fixture passed: a seed binary built with
  Rhiza v0.38.0 wrote a committed run and journal, was killed with SIGKILL,
  and the candidate v0.40.0 binary reopened the same disposable DataDir. The
  stored result and journal were preserved, replay dispatched zero model calls,
  and a new run used the recovered history. The test passed in 1.79 seconds.
- The opt-in three-voter HA test passed against a local VersityGW S3 store with
  before-ack durability: three voters replicated a native run, one voter was
  closed, and the remaining two-voter quorum completed a write and read. It
  passed in 3.06 seconds. The test still skips when its S3 environment is not
  provided.
- The published v0.40.0 operator image exists at
  `ghcr.io/mrchypark/rhiza-operator@sha256:99059fcc9975eeab09e4ff2daa7e7328abd9af3ebc78633cc9b2244cfe9963ce`.
  The operational profile templates and CRD check version were updated to this
  release, and the guard-only profile decoder test passed.

## Compatibility boundary

v0.40.0 makes compression and inline archive tails opt-in for new clusters.
Older readers cannot open the new format. Inline tails additionally require
compression, conditional writes, a fresh prefix, fixed direct multi-voter HA,
identical voter settings, and are not supported for Local, managed, learner,
reconfiguration, seal/fork, or automatic archive GC. Beesuh's existing format
and default configuration were used for the recovery and HA checks above; the
new opt-in format was not enabled or migration-tested.

Keep v0.38.0 data and binaries until a verified upgrade is complete. Do not
mix versions in HA or assume rolling upgrades are supported. v0.40.0 does not
replace the earlier v0.37.0-to-v0.38.0 logical migration requirement.

The v0.40.0 profile/CRD files were checked locally, but a fresh live Kiri or
managed-Kubernetes drill was not run and is not claimed as verified. Validate
object-store access, voter membership, cross-Pod linearizable reads, and the
actual deployed image digest before production use.
