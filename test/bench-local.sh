#!/bin/sh
# Measures a mount in a container of its own, with the server beside it. There is no virtax here: a stand-in says who
# calls. What it is worth on virtax, test/virtax/run.sh measures.
set -eu
cd "$(dirname "$0")/.."
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
export GOOS=linux CGO_ENABLED=0
go build -o "$out/bench" ./cmd/bench
go test -c -o "$out/t" ./cmd/forkmount
docker run --rm --init --network none --cpus "${CPUS:-6}" --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor=unconfined \
    --tmpfs /tmp:exec,size=3g -v "$out:/x:ro" -e FORKMOUNT_BENCH=/x/bench "${IMAGE:-python:3.11-slim}" /x/t -test.run TestBench -test.v
