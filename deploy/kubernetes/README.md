# Kubernetes deployment

## Managed deployment

Start with [the official Rhiza Operator and integrated Beesuh runtime](rhiza/).
See the historical [v0.37.0 Kiri three-voter inbox test and setup](../../docs/kiri-beesuh-verified-2026-12-15.md).
The Operator manages a `RhizaCluster`; each Beesuh Pod runs its own Rhiza
voter in process. Do not apply this directory's Local StatefulSet or add a
database sidecar. Three Ready Pods do not by themselves prove quorum or
application failover. Check voter membership and cross-Pod linearizable reads.

### Rhiza v0.51.1 deployment checks

Match the Beesuh binary's Rhiza dependency, Operator and profile `InitImage`
to v0.51.1. Stop if a template or historical recipe still selects an older version.
Verify the installed CRDs and RBAC with the administrator and confirm that
only one Operator watches the target namespace. Do not modify shared CRDs
or another application's watcher. Use a dedicated namespace, private runtime
Secret and isolated VersityGW bucket/prefix with `before-ack` durability.

Keep `automaticRecovery: "OFF"` for the baseline and use the top-level
`WriterImage`, `Service`, and `Policy` fields in `V1Alpha2RuntimeProfile`.
Do not add removed `EmbeddedRuntime`, `GuardOnly`, or `SQLSecret` fields.
If quorum is lost or the recovery generation changes, stop business traffic and follow
the [recovery boundaries](../../docs/ha-operations.md) before any activation.
See the [prior v0.40.0 assessment](../../docs/rhiza-0.40.0-assessment.md).

### Embedded writer: disposable manual drill

These are the embedded writer recovery contract requirements carried by this v0.51.1 profile, **not**
the ordinary [inbox manifest](rhiza/cluster.yaml). See the
[historical Kiri drill report](../../docs/kiri-beesuh-guardonly-2026-12-15.md) for observed v0.38.0 results.
This is a one-time generation change, not continuous disaster recovery.

1. **Check the binary first.** Wrap the complete HTTP mux exactly once,
   outermost, with `GuardProbeHandler(mux, rt.Host().GuardProbe)`. Keep
   `GET /recovery/probe` private; authenticate with the Rhiza admin bearer,
   not the Beesuh operator token. Verify unauthorized requests fail and
   authenticated probes reach the guard. Do not override
   `RHIZA_GENERATION_GUARD`. Stop if the image lacks this integration.
2. Use a fresh, disposable namespace and storage prefix, official namespaced
   `guard-only-rbac` and fixed NoPVC topology. No rolling updates, scaling
   or reuse. For automated S3 tests use isolated Floci 2.6.0
   (`floci/floci@sha256:8e4febf54c41f18b68d7970e81143fea68ed5f50c54688fae0f23a122587a7b5`)
   with test credentials and a disposable bucket, not the local development
   VersityGW endpoint. Never fall back to live storage.
3. Pin both Operator and `InitImage` to the verified **v0.51.1**
   `ghcr.io/mrchypark/rhiza-operator@sha256:<digest>` image (the historical
   v0.38.0 drill recorded in [kiri-beesuh-guardonly-2026-12-15.md](../../docs/kiri-beesuh-guardonly-2026-12-15.md)
   used `sha256:c7e6734e26f7d94c9ae7294e41944fbb548de95f4be8f2d7645c718ae12c972a`;
   do not pair it with v0.51.1).
   Set `WriterImage` to the **same Beesuh image by digest** as the sole
   application container. Use immutable Secret `runtime`, key `runtime.json`,
   with top-level `WriterImage`, `Service`, and `Policy` fields (do not add
   removed `EmbeddedRuntime`, `GuardOnly`, or `SQLSecret` fields). Use
   `before-ack-guard-v1`, three replicas, `automaticRecovery: "OFF"`,
   HTTP readiness at `GET /readyz` on port 8080 and UDP peer port 9090.
   Even with `OFF`, the runtime decoder requires positive `Policy`
   thresholds. Use the [profile](rhiza/guard-only/profile.template.json)
   values: `failureGraceSeconds: 300`, `cooldownSeconds: 3600`,
   `maxRecoveriesPerDay: 1` and `allowDataLoss: false`.
4. Record the source CR UID as `sourceUID`. Select the source on the private
   Service with `rhiza.mrchypark.dev/cluster-uid: <sourceUID>` and
   `rhiza.mrchypark.dev/generation: "0"`. Save the Service UID. Manual
   `OFF` does not require `embedded-guard-armed`; it applies only to automatic
   modes `A` and `B`. Never forge it.

   Probe **each of the three source Pods directly**, bypassing the Service.
   Check `/readyz` before and after. Require HTTP 403 for missing and wrong
   credentials on the private `GET /recovery/probe?nonce=<fresh-nonce>`.
   With the runtime admin bearer, require HTTP 200, an exact echo of a fresh
   nonce per Pod and a voter witness with a nonempty MAC. Check distinct
   voter identities, readiness and quorum. MAC presence alone does not
   verify the signature. Commit a unique test write on one Pod and confirm
   the same data by strong reads on the other two. Retain the receipt,
   read results, direct source endpoints and successful authenticated
   controls outside the cluster for post-cutover fencing checks.
5. **Irreversible: permanently seals the source.** Only on your own disposable
   fixture, stop business traffic and recheck namespace, Service UID, source
   UID and selector. Abort on any mismatch. Trigger manual recovery by
   annotating that Service with
   `rhiza.mrchypark.dev/recover-source-uid=<sourceUID>`. Never annotate a
   shared Service or retry against a replacement UID.
6. Require the same Service UID, a different CR UID, three Ready replacement
   voters and the original data on strong reads through the replacement.
   Verify strong reads **and** writes against the old generation are denied;
   use the original source path and retain the generation rejection for
   each operation. Use a fresh disposable write key, not a replay of the
   acknowledged request. A routing change, failed authentication, stale
   application owner or unreachable Pod does not prove generation fencing.
   If the source cannot be tested, report fencing as unverified.
   Preserve evidence, reconcile external effects before any activation and
   clean up only resources owned by the drill.

### Managed modes

Choose one mode:

- `-managed-passive`: runtime and health probes only.
- `-managed-inbox` (managed default): owner/epoch checks and durable job admission for trusted
  operators. The bearer token is operator-wide, not a tenant credential.
  A committed enqueue records a job; no worker runs it. Neither mode serves
  interactive chat, invokes models or tools, or guarantees external effects.
- `-managed-worker`: includes the inbox and adds native chat,
  model calls, optional browser tools and async agent tasks via `OpenManaged`.
  It starts inactive. Inbox jobs require explicit dispatch in operator mode.

Before calling `/managed/submit`, persist the source CR UID and complete
original intent outside the cluster. Choose the check by cluster identity:

- **Same UID and history:** send the original intent directly to
  `POST /managed/recover` to recover the original SQL receipt after a lost
  response, including after a Pod restart.
- **Replacement CR:** call [`POST /managed/verify-restored`](../../docs/ha-operations.md#verify-restored)
  on the restored inbox or worker with **only the Beesuh operator bearer**
  and `{"source_cluster_uid":"<original CR UID>","intent":{...}}`.
  Preserve the original token, owner, epoch and all other intent fields.
  This read-only check matches the original request ID against the restored
  token ledger and, for enqueue, the matching job. HTTP 200 with
  `state: restored` is business evidence, not a SQL receipt or proof of execution.

Missing or expired receipts and unresolved checks (HTTP 503 on restoration
verification) do not prove absence. Never resubmit under the same or a new
ID on the basis of restoration verification.

## Native worker deployment

Use a worker-capable Beesuh image on all voters. Under the Operator's managed
environment (including `POD_UID` and `RHIZA_CLUSTER_UID`), an example argument
list is:

```sh
-managed-worker -listen :8080 -managed-token-file /private/operator-token \
  -backend native -providers /config/providers.json
```

Mount a private, high-entropy operator token (at least 32 bytes after trimming)
and provide the configured model credentials on each candidate. Restrict access
to trusted operators over protected transport. By default the same operator
token protects `/v1/*`.
For optional CDP tools use a trusted `-browser-cdp` endpoint and a dedicated,
absolute, persistent `-data-dir` for browser markers, not disposable Pod storage.
That directory does not configure Rhiza's managed storage.

To serve users instead, keep the managed token and add
`-service-config /config/service.json` (worker-only alias: `-service`; choose
one). Use `-providers` with the [service provider registry and OAuth2/OIDC
configuration](../../docs/http-service-adapter.md), not static model credentials.
Route user traffic only to the active worker's `/v1/` API. Keep `/managed/*`
private and operator-authenticated. Service mode disables `/managed/dispatch`
and rejects both `-browser-image` and `-browser-cdp`.

Keep peer traffic and probes on all voters. Target individual Pods for control
and chat, not a Service balanced across owners and standbys. Follow the
[handoff procedure](../../docs/ha-operations.md) before directing work to a
new owner. Verify stale-owner rejection and reconcile model calls, browser
actions and async task state independently of SQL recovery. See the
[worker manifest](rhiza/worker.yaml) and [historical v0.37.0 Kiri worker recovery evidence](../../docs/kiri-beesuh-worker-2026-12-15.md).

For a non-bootstrap worker handoff, verify the old worker drained or
terminated and reconcile outstanding effects. Only then send exactly one
`X-Beesuh-Handoff: drained-and-reconciled` header on `POST /managed/submit`
to the new Pod. This is an operator assertion, not automatic fencing.
See the [HTTP guard](../../cmd/beesuh/managed_inbox.go) and
[managed schema through v17](../../managed_inbox.go).

## Interactive deployments

For non-managed chat, use one Local process. The [browser example](operator/)
is for one human operator, not the Rhiza Operator. Neither that example nor
the PVC profile below can be converted to managed mode by scaling replicas.

## Local single-node profile

Current source uses Rhiza v0.51.1; the v0.30.3 and image-validation details below
are historical and do not establish the current source or image's Kubernetes
runtime, PVC recovery, or upgrade behavior. See the [prior v0.40.0 assessment](../../docs/rhiza-0.40.0-assessment.md).

This profile runs one Beesuh process with embedded Rhiza v0.30.3, pinned to
[commit e0626a3b9d15c63eabc4edc559fa00c94004e3df](https://github.com/mrchypark/rhiza/tree/e0626a3b9d15c63eabc4edc559fa00c94004e3df).
Both containers specify the release image `ghcr.io/mrchypark/beesuh:v0.4.0`
with `imagePullPolicy: IfNotPresent`. Verify that this version's CI and image
publication have completed successfully before deployment. The published
`ghcr.io/mrchypark/beesuh:v0.3.0` lacks both the new
`-storage-init` flag and Rhiza v0.21.1 and cannot run this profile's init command.
There is no separate Rhiza server, Operator, or RBAC resource. Keep `replicas: 1`;
this is not a Rhiza cluster or an HA deployment. The profile targets Linux/amd64.

### Prerequisites

- A cluster supporting StatefulSet PVC retention and `ReadWriteOncePod`, with a
  default StorageClass backed by a compatible CSI driver. No StorageClass is
  selected explicitly. The dedicated 10Gi PVC must support UID/GID 10001 and
  `fsGroup: 10001`; `OnRootMismatch` governs kubelet ownership handling where
  applicable (CSI drivers may handle mount groups themselves).
- An externally supplied ConfigMap named `beesuh-config` in the target namespace,
  with keys `service.json` and `providers.json`. Follow the
  [HTTP authentication configuration](../../docs/http-service-adapter.md) using
  real issuer endpoints and credential-free provider routing. Set the service
  field `client_secret_file` to `/run/beesuh-client-secret`.
- An existing Secret named `beesuh-oauth-client` with key `client-secret`, holding
  the OAuth confidential client's secret, readable by UID/GID 10001. No human
  tokens or model credentials belong in these resources. The file uses a read-only
  `subPath` mount: restart the pod after rotating this Secret. Restart after
  changing configuration as well; Beesuh loads configuration at startup.

### Local initialization and reopen validation

The init container executes the application-owned command directly, as UID 10001:

```sh
/usr/local/bin/beesuh -storage-init -data-dir /data/beesuh
```

It acquires the same `runtime.lock` as the main runtime, calls SDK `rhiza.Open`
with the existing application configuration, then closes the DB and releases the
lock. Open or Close errors fail init and prevent the main container from starting.
It needs no provider, model, or authentication configuration and starts no HTTP
listener. Directory creation is handled by the storage open path; no shell or
separate mkdir container is needed. Existing incompatible volume permissions
require operator correction.

Init and main use the same image, UID/GID, mounted PVC, application data root
`/data/beesuh`, and Rhiza DataDir `/data/beesuh/rhiza`. Both use NodeID `beesuh`,
PeerAddr `127.0.0.1:0`, and the same default embedded single-voter `Local: false`
configuration without `LocalArchive` or an object store. The main process opens
the same storage again before serving requests. This is local initialization and
reopen validation on the retained PVC and may recover its durable local WAL;
it does not recover a lost volume or complete uncertain application
work. Use a fresh dedicated PVC initially and retain that PVC on restarts; do not
reuse another database's directory.

This sequence follows the [embedded lifecycle contract](https://github.com/mrchypark/rhiza/blob/e0626a3b9d15c63eabc4edc559fa00c94004e3df/docs/embedded-lifecycle.md#L9-L31).
The separate [official Local archive init guide](https://github.com/mrchypark/rhiza/blob/e0626a3b9d15c63eabc4edc559fa00c94004e3df/docs/local-init-container-recovery.md)
documents a real app-owned SDK Open/Close example specifically for `Local: true`
with an object store and `BeforeAck`; allowing a PVC does not make it a universal
no-archive recovery contract. That remote archive example applies only
if Beesuh later configures that feature consistently in both modes, including
storage identity and credentials. That example uses `Local: true` and
`BeforeAck`; its archive durability and `Async` loss-window conditions do not
apply to this profile, which has no archive. No object storage or no-PVC mode is
introduced here.

The guide does not qualify Kubernetes deployment, fencing, or production cloud
providers. The [v0.21.1 release disclosure](https://github.com/mrchypark/rhiza/releases/tag/v0.21.1)
also reports an unresolved S3 `TestEmbeddedObjectStorageCheckpointAndTailTotalLoss`
failure, `Local maintenance control changed during read`
([upstream job](https://github.com/mrchypark/rhiza/actions/runs/40697711614/job/122848820051)).
That archive-path failure is outside Beesuh's current no-archive configuration;
it establishes neither a Beesuh reproduction nor remote recovery guarantees.

PVCs are retained on scale-down and StatefulSet deletion. Retention is not a
backup; actual storage preservation also depends on the PV reclaim policy.
Manual PVC deletion remains destructive. Do not force-delete a pod or start a
second writer while the original process may still be using its data. One replica
and RWOP are not fencing: establish that the previous writer has stopped.

### Render and deploy

The release workflow validates the version tag and tests its resolved commit
before publishing the Linux/amd64 image. It publishes only the requested version
tag, with no `latest` or commit-SHA image tag. Wait for the v0.4.0 workflow,
including image publication, to succeed before using this profile. Any Kustomize
image override must cover both init and main and use an explicit version or digest.

Validate offline without contacting a cluster:

```sh
kubectl kustomize deploy/kubernetes
```

After separately supplying the ConfigMap and Secret, an authorized operator can
apply to an explicitly selected context and namespace:

```sh
kubectl --context "$KUBE_CONTEXT" --namespace "$KUBE_NAMESPACE" apply -k deploy/kubernetes
```

The ClusterIP Service exposes port 8080 only within the cluster. HTTP requests
require authentication; no anonymous success endpoint is added. TCP startup and
readiness probes establish only that the listener accepts connections, not that
authentication, providers, storage recovery, or end-to-end execution works.
Init success alone does not establish readiness.
Startup has a ten-minute failure window; exceeding it can restart the container.
There is no liveness probe to trigger restarts during a stalled operation.

The pod allows 120 seconds for termination. HTTP shutdown has a 15-second timeout;
the subsequent database close is unbounded, so the pod grace period cannot
guarantee close completion before Kubernetes sends SIGKILL. The current source
propagates Close errors. Review shutdown
and recovery behavior with the actual storage driver before operational use.

Offline rendering does not verify admission, CSI permissions and single-pod
attachment, image execution with a read-only root filesystem and writable `/tmp`,
OAuth/provider connectivity, database startup/recovery, or graceful termination.
With the Rhiza module verified as v0.30.3 locally, full-package (`./...`) normal
tests and `go vet` passed with exit code 0; the full race run was stopped before
completion and is not claimed here. Tests cover fresh and repeated
init, absence of application migrations during init, writer-lock conflicts,
invalid CLI arguments, and lock release after failed initialization. A retained
local-directory test also passed: runtime writes a result, closes, init opens and
closes the same storage, and runtime reopens and returns the stored result without
another model request. This is not a Kubernetes PVC recovery test.
Offline `kubectl kustomize deploy/kubernetes` rendering passed.

Docker CI checks init and main execution with a shared volume and TLS
authentication. Consult the version's release CI and release notes for actual
results. Actual Kubernetes deployment, PVC/CSI attachment and
permissions, Pod termination, and retained-PVC reopening remain unverified.
No real external OAuth/provider connectivity or volume-loss recovery result is
claimed. No archive feature tests are needed for this profile because it does
not configure an archive.
