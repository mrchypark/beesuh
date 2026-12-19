# Rhiza v0.37.0 consumer assessment

Beesuh's embedded Go SDK is pinned to [Rhiza v0.37.0](https://github.com/mrchypark/rhiza/releases/tag/v0.37.0), which requires Go 1.27.5. The prior working-tree pin was v0.30.3. The Docker builder uses Go 1.27.5. Direct mode uses `rhiza.Open`; managed modes use the official `managedruntime.OpenFromEnvironment` Host.

Rhiza's [operator guide](https://github.com/mrchypark/rhiza/blob/v0.37.0/docs/operator-guide-ko.md) describes the v1alpha2 API, `replicas` (3–64), managed Deployment or PVC modes, and a separate fixed-PVC mode without live scaling. Its operator, init image and SDK must match. Rhiza's [managed request contract](https://github.com/mrchypark/rhiza/blob/v0.37.0/docs/managed-internal-request-api.md) uses append-only durable objects with policy 9 or 10; that does **not** establish a prohibition on SQL UPDATE or DELETE. Policy 7/8 managed startup and automatic old-WAL conversion are unsupported. The earlier assertion that mutable SQL itself was incompatible was incorrect.

The Operator starts a process per voter. Beesuh separates voter readiness from business ownership: passive and inbox modes never execute native work, and worker mode requires explicit ownership and activation. Neither a fixed ordinal nor a Kubernetes Lease proves a partitioned previous owner stopped external work. Fixed-PVC business deployment is not supported.

The CLI rejects fixed-PVC RHIZA_PVC_CONFIG. It detects `RHIZA_APP_MODE=managed` or the presence, even empty, of `RHIZA_CLUSTER_NAME`, or `RHIZA_CLUSTER_UID` and defaults to managed inbox, not the direct worker. It validates the managed environment through `managedruntime.AppConfigFromEnvironment` and opens it with `managedruntime.OpenFromEnvironment`; incomplete or conflicting identity fails startup. Inbox requires `-listen`, `-managed-token-file`, `POD_UID` and `RHIZA_CLUSTER_UID`. Explicit `-managed-passive` selects probes only; explicit `-managed-inbox=false` alone cannot fall back to a direct worker under managed identity. Standalone `POD_*` variables do not select managed mode; Rhiza's direct-mode parser rejects them when `RHIZA_APP_MODE=direct`. Direct mode rejects an explicit `RHIZA_DATA_DIR` unless it matches `<-data-dir>/rhiza`. This CLI guard does not protect other Go hosts.

Rhiza's public Host does not expose the retained original's fingerprint. Inbox recovery relies on trusted cluster/generation binding, one immutable cluster/kind/ID/intent mapping and controlled SQL/schema and trigger integrity. An absent receipt does not prove non-submission.

An earlier Kiri check built an ARM64 binary before the latest CLI guard changes, then ran single-node storage initialization and recovery repeatedly on a disposable RWO PVC, including a new-Pod remount. This does not qualify the current guard, RWOP, managed Host, multi-voter HA, or cross-version migration. The task-owned namespace, PV and temporary binary were removed; a pulled Alpine image may remain in the shared containerd cache.

The existing human-operated browser profile is unrelated to the Rhiza Operator. Direct `-rhiza-env` configuration is also distinct from operator-managed startup; the v0.37.0 multi-voter/object-store path has not been requalified here.

The previous v0.27.5-to-v0.30.3 retained-data assessment is historical. The CI fixture now builds the current Beesuh source with a v0.30.3 seed module (derived from `bb2fcedf39178bdd2e9e044dc536fa6d6dfb9713` and upgraded to Rhiza v0.30.3/LatticeDB v0.17.0) and tests it against the current v0.37.0/v0.17.0 module. A local run passed after killing the seed process: committed result replay avoided a duplicate model call and a new run used retained history. This is not a historical application binary or checkpoint/volume-loss test. Old checkpoints and archives, downgrade, mixed-version HA, provider-specific object storage, and disaster recovery remain unverified. Preserve original data and binaries and validate a copy before upgrading; do not infer rolling-upgrade support.

## Managed passive host implementation

The binary supports `-managed-passive -listen :8080` under the operator's
managed environment. It opens `managedruntime.OpenFromEnvironment`, applies
the [managed migration plan](../managed_inbox.go), and starts no business
runtime, request handlers, background workers, reservation cleanup, or external
calls. This is a host/probe integration, not a functioning HA business service.
It is deliberately not possible to enable business with a flag in this mode.

`GET /livez` is process liveness; `GET /readyz` requires both `Host.Ready` and
a linearizable read of the `sessions` schema. `GET /` reports passive mode.
Other paths are not business APIs. The listener starts after migrations finish,
so use an appropriately bounded Kubernetes startup probe. Readiness is not a
substitute for checking the cluster's three voters and applied voter count.
On termination HTTP is drained before the Rhiza host is closed; close errors
are returned. Migration or readiness startup failures stop the process. A
migration failure with uncertain commit must be investigated using Rhiza's
original request/receipt recovery semantics; do not infer non-execution or
re-submit arbitrary business writes. Startup migrations are the only writes in
this mode and use Rhiza's own migration protocol.

All managed modes append v16 (owner and inbox) and v17
(`managed-runtime-pending`) to the direct schema. Version 17 creates
`managed_pending` (one row at most) and `managed_retired` (keyed by epoch).
Both record owner, epoch, request ID and intent hash, not the full request
body or proof of an external effect.

## Managed native worker

Unlike the probe-only path, `-managed-worker` adds a native business runtime
to the operator inbox. It is opt-in. A ready voter is not an active worker.
See [owner handoff](ha-operations.md) for the activation sequence.

The [worker HTTP guard](../cmd/beesuh/managed_inbox.go) requires exactly one
`X-Beesuh-Handoff: drained-and-reconciled` header for a handoff submitted via
`POST /managed/submit` when the prior owner is nonempty **or** the epoch is
nonzero. Missing, duplicate or incorrect values return HTTP 428. Confirm
prior drain or termination and reconcile outstanding effects before making
this assertion. It does not fence external calls. Bootstrap (empty owner,
epoch 0), inbox-only mode and `POST /managed/recover` do not require it.

After the previous worker drains (`POST /managed/drain` on the old Pod),
confirm the handoff below, then `POST /managed/activate` on the new Pod.
Both controls take the target's own UID and epoch, e.g.
`{"owner":"new-pod-uid","epoch":2}`, and return 204 on success.
Activation starts the async agent loop. Drain cancels active requests and
waits for local shutdown; it neither transfers ownership nor reverses effects.

By default the operator bearer token also protects `/v1/*`. With
`-service-config` (or worker alias `-service`) and `-providers`, the existing
authenticated user service handles `/v1/*` instead. The operator token
remains mandatory for control requests, not a substitute for user identity.
Browser options and inbox dispatch are unavailable in that configuration.

On the active Pod, distinguish these operations:

| Request | Meaning |
| --- | --- |
| `POST /v1/chat` | Native chat; use `Prefer: respond-async` for async submission. |
| `POST /managed/dispatch` with `{"workspace":"w","job_id":"job-1"}` | Operator mode only. Explicitly enqueue the committed inbox session and message as a native task. The job ID becomes the request ID; 202 does not prove completion. |
| `GET /v1/runs/job-1?workspace_id=w` | Inspect the corresponding operator run. Reserve distinct request IDs for unrelated chat and dispatch work. |
| `POST /managed/worker/recover` | Run business recovery for sessions and runs, not inbox receipt resolution or external reconciliation. |

Go hosts call `managedruntime.OpenFromEnvironment(ctx)` with an application
lifetime context, prepare the shared Host with `PrepareManagedPassive`, then
call `beesuh.OpenManaged(ctx, opts, host, owner, epoch)` for the current owner
and positive epoch. Set `opts.Native` and leave `opts.Storage` nil. The runtime borrows the Host:
drain work and close the business runtime before closing the managed runtime.
Check both close results. Direct `rhiza.Open` and a local directory lock do
not provide cluster ownership.

The adapter forces linearizable reads. Each business SQL batch starts with
an owner/epoch update requiring exactly one matching row. A stale owner
cannot commit the rest of that batch. This is not a transaction across
multiple batches, native async tasks, model calls or browser actions.
On an ambiguous write the adapter attempts bounded recovery of the original
SQL request ID without proposing it again. Migration 17 stores one pending
request ID and intent hash in Rhiza before submission. A committed batch
removes that marker atomically. Activation checks surviving evidence via
`RecoverRequest`; unresolved results block same-epoch execution. A confirmed
handoff archives pending evidence in `managed_retired` and clears pre-dispatch
reservations in the epoch-change transaction. This is not a replay queue.
The inbox recovery endpoint below
does not recover arbitrary chat writes or prove what a remote service did.
If the adapter returns `ManagedUnresolvedError`, preserve its `RequestID`.
It blocks subsequent writes on that adapter. Reconcile the original SQL
before activating another worker; reopening does not resolve the uncertainty.

Do not assume automatic election, exactly-once external effects or safe
replay after a crash. Stop and reconcile uncertain work with the receiver
before transfer; use receiver-side deduplication or fencing where available.
Do not install over shared CRDs, RBAC, or watchers; the Kiri owner controls
cluster verification and resource cleanup.

## Staged managed inbox (not job execution)

`-listen :8080 -managed-token-file /private/operator-token` selects the
operator-only admission path automatically when managed identity is injected;
`-managed-inbox` also selects it explicitly and still requires a valid managed
environment. The file must contain at least 32 bytes after trimming; use a
high-entropy token without whitespace and protect the credential and transport
(e.g. TLS at a trusted ingress). This token is administrator-wide, not the
existing OAuth user/tenant boundary. It is not a replacement for the normal chat
API and must not be exposed to ordinary users. The operator must inject
`POD_UID` and `RHIZA_CLUSTER_UID`. All voters still run their Rhiza peer host;
no voter is elected automatically and no worker or model call is started.

Managed migration v16 creates a singleton `(owner, epoch)`, an operation
token ledger and a durable message inbox. `GET /managed/owner` reads ownership
linearly. The operator sends a handoff intent to the **new** Pod using
`POST /managed/submit`; it atomically compares the previous owner and epoch,
sets the new owner to that Pod UID and increments the epoch. Bootstrap uses
empty owner and epoch 0. Stop the previous business owner and reconcile its
in-flight external effects before handoff; a DB epoch does not fence an
already-issued external call. `POST /managed/submit` also admits an `enqueue`
intent to the owner Pod: its first statement checks owner and epoch, then the
same atomic transaction inserts an operation-token ledger row and an inbox row
unique by workspace/job ID. `GET /managed/job?workspace=...&job_id=...` reads
an admitted job linearly. Neither inbox nor worker mode automatically drains
this table. Native async tasks belong to the business runtime, not this queue.

All `/managed/*` requests require `Authorization: Bearer <operator-token>`.
An enqueue body has the form:

```json
{"operation":"enqueue","token":"stable-operation-id","owner":"pod-uid","epoch":1,"workspace":"w","job_id":"job-1","session_key":"s","message":"hello"}
```

A handoff body is `{"operation":"handoff","token":"stable-handoff-id",
"owner":"old-pod-uid","epoch":1,"next_owner":"new-pod-uid"}`. Before
**any** submit, the trusted upstream operator must independently persist the
complete immutable body, cluster UID and intended operation; the inbox itself
cannot establish a durable pre-submit intent. Do not use an ephemeral Pod file
as that witness. Tokens must never be reused for another intent. The request ID
is a SHA-256 over the complete canonical intent, cluster UID and a fixed domain;
the operation ledger prevents reuse after a transaction commits. This assumes
exclusive control of this ID namespace and tables: unrestricted SQL clients
must not forge an ID or modify them. A changed original is a different ID and
must never be submitted as a retry of an unresolved operation.
The Go API rejects invalid UTF-8 before computing an ID or submitting an intent,
preventing JSON replacement from collapsing distinct invalid byte strings.

A committed response is returned only after the committed receipt's status,
slot, retention bound and error code pass validation. If a submission response
is missing, times out, or is `unresolved`, retain the original and call
`POST /managed/recover` with **the exact original body** on a caught-up Pod in
the same cluster history. Recovery uses `Host.RecoverRequest` for SQL and checks
kind, ID and committed receipt; it never submits the mutation again. Rejected,
missing, expired, mismatched or failed recovery is not a successful admission,
and missing/expired is not proof of non-execution. A lookup returning no row is
not a replacement for receipt recovery. The caller must not automatically use a
new ID or execute external effects on an ambiguous result. Receipt retention is
bounded by Rhiza; unresolved cases require manual reconciliation.

The [managed deployment assets](../deploy/kubernetes/rhiza/) were tested in the
[Kiri inbox recovery run](kiri-beesuh-verified-2026-12-15.md). The existing direct and
browser-operator assets are not managed inbox deployments. Provision any new
managed installation separately, after checking matching shared CRDs, required
RBAC and non-overlapping watcher scope; do not modify another application's
operator or storage.

The local tests exercise actual Rhiza single-node transaction semantics and
mock recovery/error handling. They do not establish managed Kubernetes receipt
recovery, multiple-voter behavior, external effects, TLS, or production readiness.
