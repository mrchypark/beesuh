#!/bin/sh
# Read-only. Run from a Beesuh checkout with the pinned Go module cached.
set -eu
context=${1:?explicit Kubernetes context required}
version=v0.54.2
chart="$(go env GOMODCACHE)/github.com/mrchypark/rhiza@$version/deploy/helm/rhiza-operator"
test "$(yq '.appVersion' "$chart/Chart.yaml")" = "$version"
result=0
test -d "$chart/crds" || { echo "missing CRD directory: $chart/crds" >&2; exit 1; }
for path in "$chart"/crds/*.yaml; do
    test -f "$path" || { echo "no CRD manifests in $chart/crds" >&2; exit 1; }
    expected=$(yq -o=json "$path")
    name=$(printf '%s' "$expected" | jq -er '.metadata.name')
    live=$(kubectl --context "$context" get crd "$name" -o json)
    printf '%s\n%s\n' "$expected" "$live" | jq -es '
      def normalized:
        .spec | .conversion //= {"strategy":"None"} |
        .names.listKind //= (.names.kind + "List");
      length == 2 and (.[0] | normalized) == (.[1] | normalized)
      and any(.[1].status.conditions[]; .type == "Established" and .status == "True")
    ' >/dev/null || {
        echo "$name: incompatible or not established ($version)" >&2
        result=1
        continue
    }
    echo "$name: matches $version"
done
exit "$result"
