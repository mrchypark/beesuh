#!/bin/sh
# Read-only. Operator 0.1.6 ships one CRD, independently of the Go SDK.
set -eu
context=${1:?explicit Kubernetes context required}
chart=oci://ghcr.io/mrchypark/charts/rhiza-operator@sha256:fb7ccc834312697110618fe668c01f4e1154700613d3dac4e068eb67a35d5b89
manifest=$(helm show crds "$chart")
expected=$(printf '%s\n' "$manifest" | yq -o=json '.')
name=$(printf '%s' "$expected" | jq -ser '
  select(length == 1) | .[0] | select(.kind == "CustomResourceDefinition")
  | .metadata.name | select(. == "rhizaclusters.rhiza.mrchypark.dev")')
live=$(kubectl --context "$context" get crd "$name" -o json)
printf '%s\n%s\n' "$expected" "$live" | jq -es '
  def normalized:
    .spec | .conversion //= {"strategy":"None"} |
    .names.listKind //= (.names.kind + "List");
  length == 2 and (.[0] | normalized) == (.[1] | normalized)
  and any(.[1].status.conditions[]; .type == "Established" and .status == "True")
' >/dev/null || {
    echo "$name: incompatible or not established (operator v0.1.6)" >&2
    exit 1
}
echo "$name: matches operator v0.1.6"
