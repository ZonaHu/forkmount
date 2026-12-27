#!/bin/sh
# Runs a package's tests on Linux, in memory: test/linux.sh ./internal/store -test.run Crash
# For computers that are not Linux themselves, or whose disk is slow to sync. CPUS limits what it takes.
set -eu
cd "$(dirname "$0")/.."
package=$1
shift
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
GOOS=linux CGO_ENABLED=0 go test -c -o "$out/t" "$package"
timeout=${TIMEOUT:-100}
docker run --rm --init --network none --cpus "${CPUS:-4}" -e GOMAXPROCS="${CPUS:-4}" -e GOGC -e FORKMOUNT_SEED -e FORKMOUNT_ROUNDS -e FORKMOUNT_LOG \
    --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor=unconfined \
    --tmpfs /tmp:exec,size=2g -v "$out/t:/t:ro" -w /tmp "${IMAGE:-python:3.11-slim}" \
    timeout -s KILL "$((timeout + 10))" /t -test.timeout "${timeout}s" "$@"
