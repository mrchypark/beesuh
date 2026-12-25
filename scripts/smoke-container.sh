#!/bin/sh
set -eu
test "${CI:-}" = true || { echo 'Functional container smoke requires an isolated CI runner' >&2; exit 1; }

image=${1:?container image is required}
work=$(mktemp -d "${TMPDIR:-/tmp}/beesuh-smoke.XXXXXXXX")
containers=''
network=''
volumes=''

cleanup() {
  result=$?
  trap - EXIT HUP INT TERM
  for id in $containers; do
    docker logs "$id" >"$work/$id.log" 2>&1 || true
    if ! docker rm -f "$id" >/dev/null 2>&1; then
      printf 'Could not remove smoke container %s\n' "$id" >&2
      result=1
    fi
  done
  for volume in $volumes; do
    if ! docker volume rm "$volume" >"$work/volume-cleanup.log" 2>&1; then
      printf 'Could not remove smoke volume %s\n' "$volume" >&2
      result=1
    fi
  done
  if [ -n "$network" ]; then
    if ! docker network rm "$network" >/dev/null 2>&1; then
      printf 'Could not remove smoke network %s\n' "$network" >&2
      result=1
    fi
  fi
  if ! docker info >/dev/null 2>&1; then result=1; fi
  if [ "$result" -eq 0 ]; then
    rm -rf "$work"
  else
    printf 'Smoke failed; logs preserved at %s\n' "$work" >&2
  fi
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' HUP TERM

image=$(docker image inspect --format '{{.Id}}' "$image")
network=$(docker network create --internal "beesuh-smoke-$(basename "$work")")

run_check() {
  check=$1
  shift
  id=$(docker create --network "$network" "$image" "$@")
  containers="$id $containers"
  docker start -a "$id" >"$work/$check.log" 2>&1 || true
  test "$(docker inspect --format '{{.State.ExitCode}}' "$id")" -ne 0
}

help=$(docker create --network "$network" "$image" -help)
containers="$help $containers"
test "$(docker inspect --format '{{.Config.User}}' "$help")" = beesuh
docker start -a "$help" >"$work/help.log" 2>&1
test "$(docker inspect --format '{{.State.ExitCode}}' "$help")" -eq 0

run_check no-service-config -listen 0.0.0.0:8080
grep -q -- '-listen requires -service-config' "$work/no-service-config.log"

run_check removed-flag -operator-http
grep -q -- 'flag provided but not defined: -operator-http' "$work/removed-flag.log"

volume="beesuh-smoke-$(basename "$work")"
volumes="$volume $volumes"
docker volume create "$volume" >"$work/volume-create.log"

init=$(docker create --network "$network" --mount "type=volume,src=$volume,dst=/data" \
  "$image" -storage-init -data-dir /data/storage)
containers="$init $containers"
docker cp "$init:/data" "$work/empty-data"
test -z "$(ls -A "$work/empty-data")"
docker start -a "$init" >"$work/storage-init.log" 2>&1
test "$(docker inspect --format '{{.State.ExitCode}}' "$init")" -eq 0
docker cp "$init:/data/storage" "$work/initialized-storage"
test -n "$(ls -A "$work/initialized-storage")"

printf '%s\n' 'retained storage sentinel' >"$work/sentinel"
docker cp "$work/sentinel" "$init:/data/storage/sentinel"
docker start -a "$init" >"$work/storage-init-repeat.log" 2>&1
test "$(docker inspect --format '{{.State.ExitCode}}' "$init")" -eq 0
docker cp "$init:/data/storage/sentinel" "$work/sentinel-after"
cmp "$work/sentinel" "$work/sentinel-after"

run_check storage-init-listen -storage-init -data-dir /data/must-not-exist -listen 0.0.0.0:8080
grep -q -- '-storage-init cannot be combined with -listen' "$work/storage-init-listen.log"
docker cp "$id:/data" "$work/rejected-data"
test -z "$(ls -A "$work/rejected-data")"

printf '%s\n' 'Container CLI, nonroot user, standalone storage init, repeat init with sentinel, and incompatible flag checks passed.'
