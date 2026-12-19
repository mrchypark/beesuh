#!/bin/sh
# Outputs private files only. Never applies or annotates resources.
set -eu
umask 077
cd "$(dirname "$0")"
: "${NS:?fresh namespace}" "${IMAGE:?Beesuh digest}" "${PRIVATE:?new absolute private directory}"
case $PRIVATE in /*) ;; *) exit 2;; esac
jq -en --arg ns "$NS" --arg image "$IMAGE" '
  ($ns | length<=63 and test("^[a-z][a-z0-9-]*[a-z0-9]$")) and
  ($image | test("^[a-z0-9./:_-]+@sha256:[a-f0-9]{64}$"))' >/dev/null
case ${MODE:-inbox} in
  inbox|worker) ;;
  *) echo 'MODE must be inbox or worker' >&2; exit 2;;
esac
mkdir "$PRIVATE"
sed "s/beesuh-guard-example/$NS/g;s|REPLACE_WITH_BEESUH_IMAGE_BY_DIGEST|$IMAGE|g" cluster.yaml > "$PRIVATE/cluster.yaml"
if [ "${MODE:-inbox}" = worker ]; then
  yq -i '.spec.workload.podTemplate.spec.containers[0].args =
    ["-listen","0.0.0.0:8080","-managed-worker","-managed-token-file","/private/token",
     "-providers","/private/providers.json","-service-config","/private/service.json"]' "$PRIVATE/cluster.yaml"
fi
for file in rbac.yaml service.yaml; do
  sed "s/beesuh-guard-example/$NS/g" "$file" > "$PRIVATE/$file"
done
openssl rand -hex 32 | tr -d '\n' > "$PRIVATE/token"
test "$(wc -c < "$PRIVATE/token")" -eq 64
openssl rand -hex 32 > "$PRIVATE/admin"
jq --arg ns "$NS" --arg image "$IMAGE" --rawfile admin "$PRIVATE/admin" '
  .GuardOnly.WriterImage=$image |
  .Storage |= (.admin_token=($admin|rtrimstr("\n")) |
    .objstore_endpoint=("s3."+$ns+".svc:8443") |
    .objstore_bucket=$ns | .objstore_prefix=$ns |
    .objstore_region="us-east-1" | .objstore_access_key="test" | .objstore_secret_key="test")
' profile.template.json > "$PRIVATE/runtime.json"
rm "$PRIVATE/admin"
