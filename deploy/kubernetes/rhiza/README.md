# Beesuh on the official Rhiza Operator

For the separate [embedded writer recovery drill](guard-only/), use its own profile, CR, RBAC and Service. Run `sh check-crds.sh kiri` before any Kiri deployment; stop on mismatch.

For chat, models and background execution use [worker.yaml](worker.yaml)
instead of the inbox-only cluster below. Configure the model and credentials
on each voter, then [hand off and activate](../../../docs/ha-operations.md)
one Pod. The [Kiri worker test](../../../docs/kiri-beesuh-worker-2026-12-15.md)
used a single container with Lightpanda; the base worker sample omits CDP.
For browser tools, see the [single-container build and overlay](browser-worker/).

Use the v0.54.2 Operator, init image and Go SDK together. The [cluster](cluster.yaml)
runs three embedded voters, not three independent chat workers. Follow the
[Kiri setup and measured recovery](../../../docs/kiri-beesuh-verified-2026-12-15.md)
for the namespace-scoped operator, CRDs, RBAC and isolated storage prerequisites.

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
Deleting this CR alone leaves orphaned resources; clean up the dedicated
namespace, test-only cluster bindings and disposable storage separately.

## Optional Rhiza v0.54.2 settings

- **`TmpSizeLimitMiB`**: Explicitly caps the `/tmp` `emptyDir` volume (default `256`, max `8192` MiB). Set explicitly in the embedded writer profile (`guard-only/profile.template.json`) to prevent ephemeral-storage evictions during large checkpoints or worker runs.
- **`objstore_archive_inline` (`inline-s2-v1`)**: New clusters only. Reduces S3 object count and transfer size, but older leaders cannot read inline archives. Do not enable on existing clusters.
- **`Host.WatchTables` / `WatchTip` / `EphemeralPublish`**: Beesuh uses `Host.WatchTables` for immediate wakeup on `agent_tasks` and `managed_owner` changes (with existing ticker fallbacks). `WatchTip` and best-effort `EphemeralPublish`/`EphemeralSubscribe` remain available when a concrete consumer is needed (e.g., live metrics or non-durable peer hints).
