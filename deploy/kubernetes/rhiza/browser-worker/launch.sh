#!/bin/sh
# POSIX PID 1. Keep CDP alive until Beesuh has drained and disposed its context.
set -eu
umask 077
browser=
worker=
stopping=0
trap 'stopping=1' HUP INT TERM

stop_child() {
    child=$1
    remaining=$2
    if kill -0 "$child" 2>/dev/null; then
        kill -TERM "$child" 2>/dev/null || :
        while kill -0 "$child" 2>/dev/null && [ "$remaining" -gt 0 ]; do
            sleep 1
            remaining=$((remaining - 1))
        done
        if kill -0 "$child" 2>/dev/null; then
            echo "launch-worker: shutdown timeout for PID $child" >&2
            kill -KILL "$child" 2>/dev/null || :
        fi
    fi
    wait "$child" || return $?
}

cleanup() {
    status=$?
    trap - EXIT
    trap '' HUP INT TERM
    if [ -n "$worker" ]; then
        stop_child "$worker" 90 || status=$?
    fi
    if [ -n "$browser" ]; then
        stop_child "$browser" 10 || :
    fi
    exit "$status"
}
trap cleanup EXIT

# Require a credential-free HTTP proxy, not an empty option or a URL with a path.
proxy=${BROWSER_PROXY_URL:?set BROWSER_PROXY_URL to http://host:port}
authority=${proxy#http://}
host=${authority%:*}
port=${authority##*:}
case "$host" in ''|*[!a-zA-Z0-9.-]*) echo 'invalid proxy host' >&2; exit 64;; esac
case "$port" in ''|0*|*[!0-9]*) echo 'invalid proxy port' >&2; exit 64;; esac
if [ "$proxy" != "http://$host:$port" ] || [ "${#port}" -gt 5 ] || [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
    echo 'expected http://host:port' >&2
    exit 64
fi
if [ ! -d /browser-marker ] || [ ! -w /browser-marker ]; then
    echo 'writable persistent /browser-marker mount required' >&2
    exit 1
fi

listening() {
    grep -Eq '^[[:space:]]*[0-9]+:[[:space:]]+0100007F:2406[[:space:]]+00000000:0000[[:space:]]+0A' /proc/net/tcp
}
if listening; then
    echo 'loopback CDP port already occupied' >&2
    exit 1
fi
env -i HOME=/tmp PATH=/usr/local/bin:/usr/bin:/bin LIGHTPANDA_DISABLE_TELEMETRY=true \
    /bin/lightpanda serve --host 127.0.0.1 --port 9222 \
    --block-private-networks --http-proxy "$proxy" &
browser=$!
remaining=60
until listening; do
    [ "$stopping" -eq 0 ] || exit 0
    if ! kill -0 "$browser" 2>/dev/null || [ "$remaining" -eq 0 ]; then
        echo 'Lightpanda did not start' >&2
        exit 1
    fi
    sleep 1
    remaining=$((remaining - 1))
done
[ "$stopping" -eq 0 ] || exit 0
/usr/local/bin/beesuh "$@" -browser-cdp ws://127.0.0.1:9222/ -data-dir /browser-marker &
worker=$!
while [ "$stopping" -eq 0 ]; do
    if ! kill -0 "$worker" 2>/dev/null; then
        result=0
        wait "$worker" || result=$?
        worker=
        exit "$result"
    fi
    if ! kill -0 "$browser" 2>/dev/null; then
        echo 'Lightpanda exited; stopping worker' >&2
        exit 1
    fi
    sleep 1
done
