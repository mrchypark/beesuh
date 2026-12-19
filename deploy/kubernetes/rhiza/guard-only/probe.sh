#!/bin/sh
# One direct Pod port-forward at a time. No redirects, proxy or bearer in argv.
set -eu
port=${1:?loopback port}
profile=${2:?private runtime.json}
case $port in *[!0-9]*) exit 2;; esac
base=http://127.0.0.1:$port
request() { curl -q --noproxy '*' --max-time 12 -sS "$@"; }
ready() { test "$(request -o /dev/null -w '%{http_code}' "$base/readyz")" = 204; }
ready
nonce=$(openssl rand -hex 32)
url="$base/recovery/probe?nonce=$nonce"
code=$(request -o /dev/null -w '%{http_code}' "$url")
case $code in 403) ;; *) echo "Unexpected unauthenticated status $code" >&2; exit 1;; esac
# Missing headers are rejected by Beesuh before the runtime sees the request.
# Also reach the runtime with a well-formed but unrelated bearer.
wrong=$(openssl rand -hex 32)
denied=$(printf 'Authorization: Bearer %s\n' "$wrong" | request -H @- -o /dev/null -w '%{http_code}' "$url")
test "$denied" = 403 || { echo "Unexpected wrong-bearer status $denied" >&2; exit 1; }
header=$(jq -er '.Storage.admin_token | select(test("^[a-fA-F0-9]{64}$")) | "Authorization: Bearer " + .' "$profile")
reply=$(printf '%s\n' "$header" | request -f -H @- -w '\n%{http_code}' "$url")
test "$(printf '%s' "$reply" | tail -n 1)" = 200
printf '%s\n' "$reply" | sed '$d' | jq -es --arg n "$nonce" '
  def present: type=="string" and length>0;
  def tip: type=="number" and .>=0 and floor==.;
  length==1 and (.[0] |
    .nonce==$n and (.mac|present) and ((.excluded // "")=="") and
    (.status | (.node_id|present) and (.cluster_id|present) and
      .durability=="before-ack" and .ready==true and .quorum==true and
      (.certified_tip|tip) and (.applied_tip|tip) and (.archive_tip|tip)))
' >/dev/null
ready
echo "Ready before/after; missing $code; wrong bearer $denied; authenticated nonce echoed with MAC (not independently verified)"
