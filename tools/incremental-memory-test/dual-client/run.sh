#!/bin/bash
# Copyright 2026 The gVisor Authors.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

here=$(cd -- "$(dirname -- "$0")" && pwd)
if [[ ${1:-} != --isolated ]]; then
    if (( $# < 3 )); then
        echo 'Usage: run.sh RUNSC JUICEFS SCRATCH_DIR [options]' >&2
        exit 2
    fi
    runsc=$(realpath -e "$1")
    juicefs=$(realpath -e "$2")
    scratch=$(realpath -e "$3")
    shift 3
    test -x "$runsc" && test -x "$juicefs" && test -d "$scratch" || exit 2
    work=$(mktemp -d "$scratch/dual-client.XXXXXXXX")
    echo "Results in $work"
    exec unshare --mount --pid --fork --kill-child --mount-proc \
        bash "$here/run.sh" --isolated "$runsc" "$juicefs" "$work" "$@"
fi

# The mounts and workload must die with this namespace.
[[ $$ == 1 ]] || exit 2
mount --make-rprivate /
runsc=$2
juicefs=$3
cd "$4"
shift 4
mkdir rootfs ro rw objects
cp "$(command -v busybox)" rootfs/busybox
cc -Wall -static -O3 -D_FILE_OFFSET_BITS=64 "$here/workload.c" -o rootfs/work
db="sqlite3://$PWD/metadata.db"
"$juicefs" format --bucket "$PWD/objects" --storage file --trash-days 0 \
    "$db" dualtest >format.log 2>&1

pids=()
cleanup() {
    local failed=0
    for m in ro rw; do
        if mountpoint -q "$m"; then
            umount "$m" || failed=1
        fi
    done
    for pid in "${pids[@]}"; do
        kill "$pid" 2>/dev/null || true
        wait "$pid" || true
    done
    if (( failed )); then exit 1; fi
}
trap cleanup EXIT
for m in rw ro; do
    flags=()
    if [[ $m == ro ]]; then flags+=(--read-only); fi
    "$juicefs" mount --no-usage-report --no-bgjob --cache-dir "$PWD/$m-cache" \
        --cache-size 0 --buffer-size 300 --no-syslog --metrics 127.0.0.1:0 \
        --atime-mode noatime "${flags[@]}" "$db" "$PWD/$m" >"$m.log" 2>&1 &
    pids+=("$!")
    for i in {1..120}; do
        mountpoint -q "$m" && break
        sleep .1
    done
    mountpoint -q "$m" || { tail "$m.log"; exit 1; }
done
python3 -IBu "$here/measure.py" "$runsc" "$@" | tee phases.log
