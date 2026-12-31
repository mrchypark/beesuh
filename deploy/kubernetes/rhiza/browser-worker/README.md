# Managed browser worker (one application container per voter)

Use this **instead of** deploying [worker.yaml](../worker.yaml) directly. The
[v0.37.0 Kiri fixture](../../../../docs/kiri-beesuh-worker-2026-12-15.md)
found that a second application container passed admission but failed managed
initialization. This sample packages the same pinned Lightpanda base and a
compiled Beesuh binary, not the fixture model. It has not been run on Kiri.

## Build and render locally

From the repository root, set IMAGE to your registry and unique tag, PLATFORM
to the target (e.g. linux/arm64), NS to a fresh namespace, LOGICAL_ID to a
fresh identity, and OUT to a new private directory outside the checkout.
Use BuildKit's named context because the root .dockerignore excludes deploy/.
Keep credentials and private rendered files out of the launcher context.

```sh
set -eu
: "${IMAGE:?}" "${PLATFORM:?}" "${NS:?}" "${LOGICAL_ID:?}" "${OUT:?}"
sample=deploy/kubernetes/rhiza/browser-worker
docker buildx build --build-arg RHIZA_OBJSTORE_TAGS=s3 --platform "$PLATFORM" --load -t "$IMAGE" \
  --build-context worker-launcher="$sample" -f "$sample/Dockerfile" .
# Publish through your registry workflow; use the resulting immutable digest below.
umask 077
mkdir -p "$OUT/render"
cp "$sample/../worker.yaml" "$OUT/render/worker.yaml"
cp "$sample/browser.kustomization.yaml" "$OUT/render/kustomization.yaml"
cp "$sample/marker-pvc.yaml" "$OUT/marker-pvc.yaml"
kustomize build "$OUT/render" > "$OUT/cluster.yaml"
export NS LOGICAL_ID
yq -i '.metadata.namespace = strenv(NS) | .spec.logicalID = strenv(LOGICAL_ID)' "$OUT/cluster.yaml"
```

Edit the rendered files before creation:

- Replace the image with the published digest and set the real model URL and
  ID. Keep the original args, no command override. The launcher appends
  `-browser-cdp ws://127.0.0.1:9222/` and `-data-dir /browser-marker`.
  For model authentication use a Secret-backed `BEESUH_MODEL_API_KEY` if needed.
  This is an operator-only workflow, not multi-tenant service mode.
- Set the PVC storage class to a dedicated retained **ReadWriteMany** filesystem
  supporting coherent exclusive file creation, file and directory fsync, and
  UID/GID 10001 write access. All three voters must see the **same** marker.
  Do not use per-Pod storage or emptyDir for it. The PVC is not Rhiza storage.
  Only /tmp is disposable. Verify the operator's injected mounts work with
  this UID and read-only root. Size memory for both processes; GOMEMLIMIT
  does not cover Lightpanda. The inherited limits are fixture values.
- Follow the [operator prerequisites](../README.md) for an isolated namespace,
  matching CRDs, one watcher, RBAC, runtime profile, inbox token, and CA bundle.
  Use the rendered CR **instead of** the inbox example. Provide a required
  ConfigMap named `browser-egress` with key `browser-proxy-url` set to
  `http://approved-proxy.example:3128` (replace with your gateway; no credentials,
  path or trailing slash). Do not expose CDP with a port, Service or ingress.

## Before launch

Independently enforce and verify [browser egress restrictions](../../operator/README.md)
including DNS, redirects, IPv6, UDP, direct connections, metadata and internal
addresses. Allow required Rhiza peer, storage, model and control-plane traffic
without enabling a browser bypass. The HTTP proxy and `--block-private-networks`
are defense in depth. Pod policies cannot distinguish these same-UID processes.
Lightpanda starts with a minimal environment but shares the worker's filesystem,
loopback and trust boundary. Use trusted sites only; do not deploy if isolation
or anti-bypass requirements cannot be met.

With the inputs provisioned in the approved **new** namespace, validate both
files first. These commands do not create resources:

```sh
: "${CONTEXT:?}" "${NS:?}" "${OUT:?}"
for file in marker-pvc cluster; do
  kubectl --context "$CONTEXT" -n "$NS" create --dry-run=server --validate=strict \
    -f "$OUT/$file.yaml"
done
```

For an authorized fresh install, create the PVC first, then the CR using the
same commands without `--dry-run=server`. Check PVC binding, operator events,
three Ready Pods, three applied voters (use runtime evidence if the CR omits the count), and cross-Pod linearizable reads before
[manual handoff and activation](../../../../docs/kiri-beesuh-worker-2026-12-15.md).
Route work to the active owner only. Use one workspace/session per browser
worker; even browser_close does not transfer that binding. Verify navigation,
snapshot and close against an approved test page, not just readiness.

## Shutdown and recovery

PID 1 waits up to 60 seconds for the loopback TCP listener (not a CDP or proxy
health check). It stops the worker if Lightpanda exits and stops Lightpanda if
the worker exits. TERM/INT/HUP allow Beesuh up to 90 seconds to drain and close
its browser before giving Lightpanda 10 seconds, inside a 120-second Pod grace
period. Drain explicitly before planned handoff. A crash or forced kill may leave
`browser-cdp-active`: the launcher never removes it. Stop and verify termination
of the previous browser and worker, reconcile pending effects and confirm no
live context remains before manually clearing a stale marker. Never auto-replay
uncertain work. Preserve the claim during replacement; retire it separately
only after reconciliation and decommissioning.
