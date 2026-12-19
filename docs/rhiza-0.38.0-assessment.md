# Rhiza v0.38.0 integration assessment

**Kiri manual drill, not production approval.** [go.mod](../go.mod) pins v0.38.0.
The [v0.37.0 assessment](rhiza-0.37.0-assessment.md) and its Kiri results
describe earlier builds. They establish neither Local DataDir reopening
with v0.38.0 nor recovery after loss of quorum.

## Local WAL boundary

With the same Beesuh source, a v0.37.0 seed acknowledged writes and was
killed and reaped. Opening its disposable DataDir under v0.38.0 failed at
manifest decoding: `invalid or unsupported WAL manifest; preserve old data and migrate logically`.
Preserve the old binary and data. Use a separate logical export/import into
a fresh DataDir; neither an in-place upgrade nor a data converter is supplied.
The CI negative control requires this specific rejection, not an arbitrary
test failure. Same-version durable recovery remains a separate positive test.

## Embedded GuardOnly

**[Kiri CRD preflight](kiri-beesuh-guardonly-2026-12-15.md) passed after correction.**
The only mismatch was the RhizaCluster schema for
`status.authority.pendingRequest.originalSQL`: v0.38.0 expects a base64
string (`format: byte`, length 4–43,692), not an object preserving unknown fields.
After a server-side dry-run, a cluster-wide recheck found zero RhizaCluster
and zero RhizaRecovery resources. The JSON patch tested the old field schema
and `resourceVersion` (`857748`) before replacing only that field's schema.
The resulting RhizaCluster CRD had `resourceVersion` `959824`.
[`check-crds.sh kiri`](../deploy/kubernetes/rhiza/check-crds.sh) confirmed both
CRDs were established and matched the v0.38.0 chart. RhizaRecovery was unchanged.
This verifies CRD compatibility only, not recovery behavior.

The [live manual drill](kiri-beesuh-guardonly-2026-12-15.md#live-isolated-run--kiri-1503-kst-onward)
then verified a sealed archive, a stable Service UID selecting a new CR UID,
three Ready replacements and restored and new inbox records. Both CRs had
generation 0. The old Pod returned 503 for strong reads and writes without
a generation-specific reason. This was not automatic detection or worker failover.

Use the [GuardOnly profile and RBAC](../deploy/kubernetes/rhiza/guard-only/)
rather than the ordinary managed example for this drill.

The [managed startup path](../cmd/beesuh/managed_passive.go) opens an embedded
runtime. The [profile](../deploy/kubernetes/rhiza/profile.template.json) uses
before-ack storage; the [worker CR](../deploy/kubernetes/rhiza/worker.yaml)
keeps automatic recovery off. Neither storage durability nor a Ready probe
proves that a restored generation can safely resume business operations.

**Source finding:** managed startup applies `managedruntime.GuardProbeHandler`
once after composing the passive, inbox or worker routes. The HTTP drain
barrier remains outside it so shutdown waits for in-flight probes. The
[handler test](../cmd/beesuh/managed_guard_test.go) is not evidence that an
Operator can authenticate to a deployed Pod or seal a generation.

- **Request identity:** [inbox IDs](../managed_inbox.go) bind the complete
  intent to the cluster UID. A new UID changes the ID; the same UID does
  not identify a recovery generation. Preserve the original ID and evidence
  outside the cluster. Use `/managed/recover` for same-history receipts.
  On the replacement, [`POST /managed/verify-restored`](ha-operations.md#verify-restored)
  uses the Beesuh operator bearer and the retained source UID and intent
  to check the restored token ledger and any enqueue job. This read-only
  evidence is neither a receipt nor permission to resubmit.
- **Ownership:** the [worker SQL guard](../managed_runtime.go) checks owner
  and epoch against the database it reaches. It cannot fence another live
  history or retract a model call. Keep workers inactive until the old
  generation is isolated and external effects are reconciled.

The Rhiza steward confirmed the [manual Embedded GuardOnly contract](../deploy/kubernetes/README.md#embedded-guardonly-disposable-manual-drill)
for v0.38.0 (`83a15f7`). The outermost authenticated probe handler and the
Operator-provided generation guard are prerequisites, not substitutes for
the application owner check. This is not continuous DR. Verify the deployed
image and require explicit denial of old-generation strong reads and writes,
three current voters and cross-Pod linearizable reads.
Compare every acknowledged job and pending intent with restored state and
receiver records, including a lost response and a crash after external
success. Any unexplained difference blocks activation. A single voter
replacement is not this drill.
