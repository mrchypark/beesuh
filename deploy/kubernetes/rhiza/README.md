# Beesuh on the official Rhiza Operator

Run `sh check-crds.sh kiri` before any Kiri deployment; stop on mismatch.

For chat, models and background execution use [worker.yaml](worker.yaml)
instead of the inbox-only cluster below. Configure the model and credentials
on each voter, then [hand off and activate](../../../docs/ha-operations.md)
one Pod. The [Kiri worker test](../../../docs/kiri-beesuh-worker-2026-12-15.md)
used a single container with Lightpanda; the base worker sample omits CDP.
For browser tools, see the [single-container build and overlay](browser-worker/).

Use the [v0.56.3 Go SDK](https://github.com/mrchypark/rhiza/releases/tag/v0.56.3) with the independently published
[Operator v0.1.6](https://github.com/mrchypark/rhiza/releases/tag/operator/v0.1.6).
Use Helm, yq v4, jq and kubectl for the read-only CRD check. It pulls the
OCI chart by digest, not the older 0.1.5 chart in the SDK. The chart ships
one CRD, `rhizaclusters.rhiza.mrchypark.dev` (v1alpha2).

- Chart: `oci://ghcr.io/mrchypark/charts/rhiza-operator@sha256:fb7ccc834312697110618fe668c01f4e1154700613d3dac4e068eb67a35d5b89` (0.1.6).
- Controller and `InitImage`: `ghcr.io/mrchypark/rhiza-operator@sha256:b93de7906233cc292c6cb666f1f732a3b0a762bd39c0a272c80319a4f97eb836`. Set Helm `image.tag` to `v0.1.6@sha256:b93de7906233cc292c6cb666f1f732a3b0a762bd39c0a272c80319a4f97eb836` to pin the default controller tag to the same index.
- Linux manifests: amd64 `sha256:e0ae580aa2f3f5f0dec5c117038ef5ab734a7a5be88acdcdde92bddcfd32d21b`, arm64 `sha256:774a47bcc22c11d66d147a18d9b9c285c2ff4348b32ae2efcf19f79594ffccf4`.

The [cluster](cluster.yaml)
runs three embedded voters, not three independent chat workers. Follow the
[Kiri setup and measured recovery](../../../docs/kiri-beesuh-verified-2026-12-15.md)
for the namespace-scoped operator, CRDs, RBAC and isolated storage prerequisites.

Build the application image with the provider enabled. For the supplied S3
profile use `docker build --build-arg RHIZA_OBJSTORE_TAGS=s3 -t beesuh:s3 .`
from the repository root (or `go build -tags s3 ./cmd/beesuh`). The default
untagged build cannot open S3. Runtime settings alone cannot enable it.

1. Replace the test namespace, logical ID and image in a copy of the manifest.
   Use the Beesuh image on every node. Keep the explicit container args: they
   replace the image's Local defaults. Managed identity selects inbox admission
   even if the explicit `-managed-inbox` flag is omitted.
2. Render [the profile](profile.template.json) privately outside the checkout.
   Replace all placeholders and the test prefix. Use an empty dedicated bucket
   or prefix, a TLS endpoint trusted by `ca.pem`, and separate random values
   for the Rhiza admin credential and the Beesuh inbox bearer token.
3. With the operator already watching the new namespace, provision the inputs
   and validate the rendered CR before creation:

```sh
set -eu
: "${NS:?fresh namespace}" "${PRIVATE:?private directory}"
kube_beesuh() { kubectl --context kiri -n "$NS" "$@"; }
kube_beesuh create configmap s3-ca --from-file=ca.pem="$PRIVATE/ca.pem"
kube_beesuh create secret generic inbox --from-file=token="$PRIVATE/token"
kube_beesuh create secret generic beesuh-runtime --from-file=runtime.json="$PRIVATE/runtime.json"
kube_beesuh create --dry-run=server --validate=strict -f "$PRIVATE/cluster.yaml"
kube_beesuh create -f "$PRIVATE/cluster.yaml"
kube_beesuh get rhizacluster beesuh -o yaml
kube_beesuh get pods
```

Use private Pod port-forwards for the [authenticated inbox and manual handoff](../../../docs/rhiza-0.37.0-assessment.md#staged-managed-inbox-not-job-execution).
Readiness is not proof of a three-voter membership. Verify the roster and
linearizable reads across Pods. Do not expose the operator token to tenants.
CR deletion does not guarantee workload preservation; clean up the dedicated
namespace, test-only cluster bindings and disposable storage separately.

## Optional Rhiza v0.56.3 settings

- **`TmpSizeLimitMiB`**: Explicitly caps the `/tmp` `emptyDir` volume (default `256`, max `8192` MiB) to prevent ephemeral-storage evictions during large checkpoints or worker runs.
- **`objstore_archive_inline` (`inline-s2-v1`)**: New clusters only (requires `RHIZA_OBJSTORE_ARCHIVE_COMPRESSION=true` / `objstore_archive_compression: true`). Reduces S3 object count and transfer size, but older leaders cannot read inline archives. Do not enable on existing clusters.
- **`before-ack` & async write pipeline tuning (`RHIZA_*` via `-rhiza-env`)**: Rhiza v0.55.0 enables multi-batch `before-ack` epoch pipelining, parallel WAL fsync + S3 durability barrier, and 8-worker parallel S3 extent uploads by default. Optional tuning knobs parsed automatically by `rhiza.ConfigFromEnv()` include `RHIZA_WAL_SYNC_INTERVAL`, `RHIZA_WAL_GROUP_COMMIT_DELAY`, `RHIZA_WAL_ASYNC_PERIODIC_SYNC`, `RHIZA_GENERATION_GUARD_LEASE_TTL`, `RHIZA_ADMISSION_LEASE_TTL`, `RHIZA_OBJSTORE_FLUSH_MAX_SLOTS`, `RHIZA_OBJSTORE_FLUSH_MAX_BYTES`, and `RHIZA_MAX_UNFLUSHED_WAL_BYTES`.
- **`Host.WatchTables` / `WatchTip` / `EphemeralPublish`**: Beesuh uses `Host.WatchTables` for immediate wakeup on `agent_tasks` and `managed_owner` changes (with existing ticker fallbacks). `WatchTip` and best-effort `EphemeralPublish`/`EphemeralSubscribe` remain available when a concrete consumer is needed (e.g., live metrics or non-durable peer hints).
