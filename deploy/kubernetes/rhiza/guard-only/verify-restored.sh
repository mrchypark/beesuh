#!/bin/sh
# Direct replacement Pod port-forward; only the Beesuh operator credential.
set -eu
port=${1:?loopback port}
private=${2:?rendered private directory}
source=${3:?source CR UID}
intent=${4:?original intent JSON file}
id=${5:?original request ID}
case $port in *[!0-9]*) exit 2;; esac
header=$(jq -Rser 'select(test("^[a-f0-9]{64}$")) | "Authorization: Bearer " + .' "$private/token")
body=$(jq -ces --arg source "$source" 'select(length==1 and (.[0]|type=="object")) | {source_cluster_uid:$source,intent:.[0]}' "$intent")
reply=$(printf '%s\n' "$header" | curl -q --noproxy '*' --max-time 12 -fsS -H @- \
    -H 'Content-Type: application/json' --data-binary @/dev/fd/3 \
    "http://127.0.0.1:$port/managed/verify-restored" 3<<BODY
$body
BODY
)
printf '%s' "$reply" | jq -es --arg id "$id" 'length==1 and .[0].state=="restored" and .[0].request_id==$id'
