#!/bin/sh
# Read-only. Operator 0.1.8 ships one CRD, independently of the Go SDK.
set -eu
context=${1:?explicit Kubernetes context required}
chart=oci://ghcr.io/mrchypark/charts/rhiza-operator@sha256:6bb20fafde0f0ec8ddb17b0843eda6d64c786df6bf4c409378592a958d30cff2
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
    echo "$name: incompatible or not established (operator v0.1.8)" >&2
    exit 1
}
echo "$name: matches operator v0.1.8"
