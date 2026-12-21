# Disposable embedded writer recovery drill (v0.49.1)

See the historical [Kiri drill evidence (v0.38.0)](../../../../docs/kiri-beesuh-guardonly-2026-12-15.md).
Use the [manual drill](../../README.md#embedded-writer-disposable-manual-drill)
for the irreversible boundary and proof requirements. No rolling, scaling, PVC,
reuse, automatic takeover or continuous DR. These scripts never seal a source.

Run from this directory with sh, jq, yq v4, openssl, curl and kubectl.
Run `sh ../check-crds.sh kiri` first. Stop on mismatch; never install CRDs or
shared roles here. Require one approved watcher, both canonical chart service
accounts in the same fresh namespace, and existing Node get and self-review
permissions (host SelfSubjectReview and SelfSubjectAccessReview, operator
SelfSubjectAccessReview). Pin both the official operator and `InitImage` in
`profile.template.json` (replacing `REPLACE_WITH_RHIZA_OPERATOR_IMAGE_BY_DIGEST`)
to the exact verified v0.49.1 digest. Check the running image, not just its tag.
Mount the disposable S3 CA on the operator as well as on Beesuh and set
`SSL_CERT_FILE` to that file. The v0.49.1 CR rejects `imagePullPolicy`;
preload the exact digest for the generated IfNotPresent Pods.
rbac.yaml supplements base RBAC with the namespaced v0.49.1 guard roles and the
cluster-scoped `rhiza-guard-host-self-review` ClusterRole/ClusterRoleBinding
(for SelfSubjectReview and SelfSubjectAccessReview); no SQL Secret grant is added. Confirm actual subject names.

Export NS (unique DNS label), IMAGE (actual Beesuh repo@sha256:digest) and
PRIVATE (new absolute directory outside checkout). Render offline:

```sh
MODE=inbox sh render.sh  # alternatively MODE=worker, not both in one directory
```

Worker mode expects private providers.json and service.json alongside token;
supply both from the outset. Keep workers inactive. Use only disposable
Floci 2.6.0 at the digest in the manual drill, service links disabled, test/test,
TLS SAN s3.$NS.svc on 8443. Create bucket $NS first; verify signed conditional
writes return 200 then 412. Put public CA bundle in $PRIVATE/ca.pem.
Do not override RHIZA_GENERATION_GUARD. After prerequisites pass:

```sh
set -eu
kube_guard() { kubectl --context kiri -n "$NS" "$@"; }
create_guard() {
  kube_guard create --dry-run=server --validate=strict -f "$1"
  kube_guard create --validate=strict -f "$1"
}
create_guard "$PRIVATE/rbac.yaml"
kube_guard create configmap s3-ca --from-file=ca.pem="$PRIVATE/ca.pem"
set -- --from-file=token="$PRIVATE/token"
if grep -q -- '-managed-worker' "$PRIVATE/cluster.yaml"; then
  set -- "$@" --from-file=providers.json="$PRIVATE/providers.json" --from-file=service.json="$PRIVATE/service.json"
fi
kube_guard create secret generic inbox "$@"
kube_guard create secret generic runtime --from-file=runtime.json="$PRIVATE/runtime.json" --dry-run=client -o json |
  jq '.immutable=true' | kube_guard create -f -
create_guard "$PRIVATE/cluster.yaml"
sourceUID=$(kube_guard get rhizacluster beesuh -o jsonpath='{.metadata.uid}')
test -n "$sourceUID"
sed "s/REPLACE_WITH_SOURCE_UID/$sourceUID/" "$PRIVATE/service.yaml" > "$PRIVATE/source-service.yaml"
create_guard "$PRIVATE/source-service.yaml"
kube_guard get service beesuh-guard -o json > "$PRIVATE/original-service.json"
```

Keep all three positive top-level `Policy` thresholds even with
`automaticRecovery: "OFF"`; otherwise the runtime profile decoder rejects
the Secret. OFF is a manual drill: the operator does **not** publish
`embedded-guard-armed` in this mode. Never create that annotation yourself.
Require three Ready voters and successful direct authenticated probes.
Check the operator's named Service get/update, host token creation, pin
ConfigMap create/get, CR create/status update, PDB get/create and both
service accounts' self-review permissions before manual recovery.
For each direct, private Pod port-forward to 8080 run
`sh probe.sh PORT "$PRIVATE/runtime.json"`. This checks 204 → missing and wrong bearer 403 → authenticated
200 with fresh nonce, MAC presence and voter fields → 204, not MAC validity
or fencing. Preserve source witness, UID, generation, original enqueue intent,
request ID, receipt and strong reads before the manual drill. After cutover run
`sh verify-restored.sh PORT "$PRIVATE" "$sourceUID" "$PRIVATE/intent.json" "$requestID"`
on each replacement. This uses only the Beesuh operator token, not the Rhiza
admin bearer. It checks restored state, not receipt recovery. Verify unchanged
Service UID and new CR UID. Compare the selector to the replacement's actual
generation: both CRs can start at 0. Check replacement quorum, old-source
strong read/write rejection and data separately. A generic 503 does not
prove a generation-specific error. Never resubmit on uncertainty.
Stop owned port-forwards and remove only the disposable namespace, emulator
data and private material after verifying ownership; check absence afterward.
