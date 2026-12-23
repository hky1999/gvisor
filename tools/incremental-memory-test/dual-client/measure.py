#!/usr/bin/env python3
# Copyright 2026 The gVisor Authors.
# SPDX-License-Identifier: Apache-2.0
"""Exercise automatic checkpoint fan-out with separate read and publish clients."""

import argparse
import errno
import json
import os
import shutil
import subprocess
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

if os.getppid() != 1 or not __debug__:
    raise RuntimeError("invoke run.sh with assertions enabled")
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("runsc", type=Path)
parser.add_argument("--ram-mib", type=int, default=256)
parser.add_argument("--file-mib", type=int, default=128)
parser.add_argument("--count", type=int, default=3)
parser.add_argument("--hold-seconds", type=int, default=3)
parser.add_argument(
    "--paired", action="store_true", help="exercise the optional lab patch"
)
parser.add_argument(
    "--reject-swapped",
    action="store_true",
    help="inject a mismatched RAM descriptor before G1",
)
options = parser.parse_args()
if (
    min(options.ram_mib, options.file_mib) < 32
    or not 1 <= options.count <= 100
    or options.hold_seconds < 0
):
    parser.error(
        "require >=32 MiB per resource, 1..100 instances and a nonnegative hold"
    )
if options.reject_swapped and not options.paired:
    parser.error("--reject-swapped requires --paired")
root = Path.cwd()
ro = root / "ro"
rw = root / "rw"
runsc = options.runsc
if (
    not os.path.ismount(ro)
    or not os.path.ismount(rw)
    or not (root / "rootfs/work").is_file()
):
    parser.error("invoke through run.sh")
assert ro.stat().st_dev != rw.stat().st_dev
try:
    (ro / "probe").touch()
except OSError as e:
    assert e.errno == errno.EROFS, e
else:
    raise RuntimeError("writable mount")
print("verified EROFS and distinct devices")
(root / "config.json").write_text(
    json.dumps(
        dict(
            ociVersion="1.0.2",
            root=dict(path="rootfs", readonly=False),
            process=dict(
                terminal=False,
                user=dict(uid=0, gid=0),
                cwd="/",
                args=["/work", str(options.ram_mib), str(options.file_mib)],
            ),
            linux=dict(
                namespaces=[
                    {"type": k} for k in ("pid", "mount", "network", "ipc", "uts")
                ]
            ),
        )
    )
)
active = set()
active_lock = threading.Lock()


def cmd(i, *args, check=True, pass_fds=(), receipt=None):
    d = root / ("live-" + i)
    d.mkdir(exist_ok=True)
    flags = [
        str(runsc),
        "--platform=systrap",
        "--network=none",
        "--ignore-cgroups",
        "--gofer-network-namespace=new",
        "--host-settings=ignore",
        "--filestore-parent-mountns=true",
        "--restore-parent-pages=immutable",
        "--restore-page-prefetch=none",
        "--root=" + str(root / ("state-" + i)),
        "--overlay2=root:dir="
        + str(d)
        + ",size="
        + str(max(512, options.file_mib + 2048))
        + "M",
    ]
    if args[0] in ("run", "create"):
        flags += ["--checkpoint-mode=auto"]
    if args[0] in ("run", "restore"):
        with active_lock:
            active.add(i)
    env = dict(os.environ)
    env.pop("RUNSC_LAB_PAIRED_FDS", None)
    if receipt is not None:
        env["RUNSC_LAB_PAIRED_FDS"] = json.dumps(receipt)
    p = subprocess.run(
        flags + list(args),
        env=env,
        pass_fds=pass_fds,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE if args[0] == "exec" else subprocess.DEVNULL,
        stderr=None if check else subprocess.PIPE,
        text=True,
        timeout=300,
    )
    if not check:
        return p
    if p.returncode:
        raise RuntimeError((i, args, p.returncode, (p.stdout or "")[-180:]))
    return (p.stdout or "").strip()


def delete(i):
    cmd(i, "delete", "--force", i)
    with active_lock:
        active.discard(i)


def guest(i, op, seed):
    script = (
        f"/busybox rm -f /result; echo {op} >/tmp.ask; "
        "/busybox mv /tmp.ask /ask; "
        "while [ ! -s /result ];do /busybox sleep 0.01;done; "
        "/busybox cat /result"
    )
    res = cmd(i, "exec", i, "/busybox", "sh", "-ec", script)
    assert res == f"{op} {seed}", (i, res, op, seed)


def restore(i, g):
    cmd(i, "restore", "--detach", "--background", "--image-path=" + str(ro / g), i)


# Experimental publication harness. Only for the disposable, single-writer lab volume.
generations = {}
receipts = {}


def identity(st):
    return {"Dev": st.st_dev, "Ino": st.st_ino, "Size": st.st_size}


def register():
    """Bind both views at publication under a single trusted writer."""
    old = rw / "G0/runsc"
    alias = rw / ".hold-G0/runsc"
    read_alias = ro / ".hold-G0/runsc"
    reader = ro / "G0/runsc"
    manifest = (old / "manifest.json").read_bytes()
    assert json.loads(manifest)["generation"] == generations["G0"]
    for path in [alias, reader, read_alias]:
        assert (path / "manifest.json").read_bytes() == manifest
    for role in ["filestore-0", "pages.img"]:
        left = (reader / role).stat()
        right = (alias / role).stat()
        assert os.path.samestat((old / role).stat(), right)
        assert os.path.samestat((read_alias / role).stat(), left)
        assert left.st_size == right.st_size and left.st_dev != right.st_dev
        receipts[role] = {
            "Reader": identity(left),
            "Copier": identity(right),
            "Role": role,
        }


def publish_cmd(i, g):
    if g == "G0" or not options.paired:
        cmd(i, "checkpoint", "--leave-running", "--image-path=" + str(rw / g), i)
        return
    opened = []

    def member(role):
        fd = os.open(
            rw / ".hold-G0/runsc" / role, os.O_NOFOLLOW | os.O_CLOEXEC | os.O_RDONLY
        )
        opened.append(fd)
        assert identity(os.fstat(fd)) == receipts[role]["Copier"]
        return dict(receipts[role], FD=fd)

    try:
        sources = {
            "Initial": generations["G0"],
            "Head": generations["G0" if g == "G1" else "G1"],
            "Root": member("filestore-0"),
        }
        if g == "G1":
            sources["RAM"] = member("pages.img")
        if options.reject_swapped and g == "G1":
            bad = json.loads(json.dumps(sources))
            bad["RAM"]["FD"] = bad["Root"]["FD"]
            result = cmd(
                i,
                "checkpoint",
                "--leave-running",
                "--image-path=" + str(rw / "rejected"),
                i,
                check=False,
                pass_fds=tuple(opened),
                receipt=bad,
            )
            assert (
                result.returncode != 0
                and "pages.img identity mismatch" in result.stderr
            ), result.stderr
            assert not (rw / "rejected/runsc").exists()
            print("rejected mismatched member without publication")
        cmd(
            i,
            "checkpoint",
            "--leave-running",
            "--image-path=" + str(rw / g),
            i,
            pass_fds=tuple(opened),
            receipt=sources,
        )
    finally:
        for fd in opened:
            os.close(fd)


def checkpoint(i, g):
    t = time.monotonic_ns()
    publish_cmd(i, g)
    info = json.loads((rw / g / "runsc/manifest.json").read_text())
    generations[g] = info["generation"]
    print(g, "ms", round((time.monotonic_ns() - t) / 1e6, 3), info["stats"])
    (root / (g + ".json")).write_text(
        json.dumps({"stats": info["stats"], "pages_bytes": info["pages_bytes"]})
    )
    if g != "G0":
        assert info["stats"]["ram_inherited"] >= (options.ram_mib - 20) * 2**20
        assert info["stats"]["root_inherited"] >= (options.file_mib - 20) * 2**20


def counters(m):
    data = {}
    for line in (m / ".stats").read_text().splitlines():
        k, _, v = line.partition(" ")
        if k.startswith("juicefs_"):
            try:
                data[k.removeprefix("juicefs_")] = float(v)
            except ValueError:
                pass
    if "fuse_ops_total_getattr" not in data and "fuse_ops_total_read" not in data:
        raise RuntimeError("missing JuiceFS counters")
    return data


def tree():
    return {
        str(p.relative_to(rw)): [
            p.stat().st_size,
            p.stat().st_mtime_ns,
            p.stat().st_ino,
            p.stat().st_nlink,
        ]
        for p in rw.rglob("*")
        if p.name not in (".stats", ".config", ".accesslog", ".control")
    }


keys = (
    "object_request_data_bytes_GET",
    "object_request_data_bytes_PUT",
    "compact_size_histogram_bytes_sum",
    "fuse_read_size_bytes_sum",
    "fuse_ops_total_write",
    "object_request_durations_histogram_seconds_GET_total",
    "fuse_ops_total_read",
)


def phase(label, fn, readonly=False):
    print("BEGIN", label, time.strftime("%H:%M:%S"))
    pre = tree()
    begin = [counters(m) for m in [ro, rw]]
    t = time.monotonic()
    fn()
    ms = round(1000 * (time.monotonic() - t), 2)
    time.sleep(0.25 if not readonly else 0)
    end = [counters(m) for m in [ro, rw]]
    post = tree()
    for view, b, a in zip(["ro", "rw"], begin, end):
        diffs = {
            k: round(a.get(k, 0) - b.get(k, 0), 5)
            for k in (set(a) | set(b))
            if k.startswith(
                (
                    "fuse_ops_total_",
                    "object_request_data_bytes_",
                    "compact_size_histogram_bytes_",
                    "fuse_read_size_bytes_",
                    "object_request_durations_histogram_seconds_",
                )
            )
            and a.get(k) != b.get(k)
        }
        item = dict(
            phase=label, view=view, elapsed_ms=ms, ns_changed=pre != post, delta=diffs
        )
        print(
            label,
            view,
            ms,
            *(int(diffs.get(k, 0)) for k in keys),
            "ns_changed",
            pre != post,
        )
        with open("counts.jsonl", "a") as f:
            print(json.dumps(item), file=f)
        if readonly or view == "ro":
            mutations = (
                "write",
                "setattr",
                "create",
                "mkdir",
                "link",
                "unlink",
                "symlink",
                "rename",
                "rename2",
                "rmdir",
                "setxattr",
                "removexattr",
                "fallocate",
                "mknod",
                "copy_file_range",
            )
            assert not any(diffs.get("fuse_ops_total_" + op, 0) for op in mutations), (
                item
            )
            assert not any(
                diffs.get(k, 0)
                for k in (
                    "object_request_data_bytes_PUT",
                    "compact_size_histogram_bytes_sum",
                    "object_request_durations_histogram_seconds_PUT_total",
                )
            ), item
        if readonly:
            assert pre == post, item
        if label == "publish0" and view == "rw":
            assert (
                diffs.get("object_request_data_bytes_PUT", 0) > 0
                and diffs.get("fuse_ops_total_write", 0) > 0
            ), item
        if label in ("publish1", "publish2") and options.paired and view == "rw":
            # With this workload even the smaller resource should cost more than all dirty data.
            assert (
                diffs.get("object_request_data_bytes_PUT", 0)
                < min(options.ram_mib, options.file_mib) * 2**20
            ), item
        if label == "verifyG1" and view == "ro":
            assert diffs.get("fuse_read_size_bytes_sum", 0) > 0, item


def wave(name, ids, action):
    b = threading.Barrier(len(ids))

    def f(i):
        b.wait(60)
        t = time.monotonic_ns()
        action(i)
        end = time.monotonic_ns()
        return dict(op=name, id=i, start_ns=t, end_ns=end, ms=round((end - t) / 1e6, 3))

    with ThreadPoolExecutor(len(ids)) as pool:
        rows = list(pool.map(f, ids))
    with open("timings.jsonl", "a") as out:
        for r in rows:
            print(json.dumps(r), file=out)
    print(
        name,
        "p50/95/99",
        *[
            sorted(r["ms"] for r in rows)[(len(rows) * q + 99) // 100 - 1]
            for q in (50, 95, 99)
        ],
    )


def record_usage():
    with open("usage.csv", "a") as file:
        rss = pss = 0
        n = 0
        for pd in Path("/proc").iterdir():
            if not pd.name.isdigit():
                continue
            try:
                stats = (pd / "smaps_rollup").read_text()
            except OSError:
                continue
            for line in stats.splitlines():
                if line.startswith("Rss:"):
                    rss += int(line.split()[1])
                if line.startswith("Pss:"):
                    pss += int(line.split()[1])
            n += 1
        print(time.monotonic_ns(), n, rss, pss, sep=",", file=file)


def launch():
    cmd("source", "run", "--detach", "source")
    cmd(
        "source",
        "exec",
        "source",
        "/busybox",
        "sh",
        "-ec",
        "until [ -f /ready ];do /busybox sleep 0.1;done",
    )


def publish():
    checkpoint("source", "G0")
    # Immutable backing name owned by the lab, created at publication only.
    hidden = rw / ".hold-G0" / "runsc"
    hidden.mkdir(parents=True)
    for file in (rw / "G0" / "runsc").iterdir():
        os.link(file, hidden / file.name)
    if options.paired:
        register()
    delete("source")


def idle():
    start = time.monotonic()
    record_usage()
    while time.monotonic() - start < options.hold_seconds:
        time.sleep(min(30, max(0, options.hold_seconds - (time.monotonic() - start))))
        record_usage()
        print(
            "hold",
            round(time.monotonic() - start, 2),
            int(counters(ro).get("object_request_data_bytes_GET", 0)),
        )


def unpublish():
    shutil.rmtree(rw / "G0")
    (rw / "G0").mkdir()
    (rw / "G0" / "unrelated").mkdir()


def cleanold():
    for p in [".hold-G0", "G0"]:
        shutil.rmtree(rw / p)


ids = ["fork" + str(i) for i in range(1, 1 + options.count)]
try:
    phase("seed", launch, True)
    phase("publish0", publish)
    phase("restore", lambda: wave("restore", ids, lambda i: restore(i, "G0")), True)
    phase("read", lambda: wave("read", ids, lambda i: guest(i, 0, 0)), True)
    phase(
        "private",
        lambda: wave("private", ids, lambda i: guest(i, int(i[4:]), int(i[4:]))),
        True,
    )
    phase("hold", idle, True)
    phase("check", lambda: wave("check", ids, lambda i: guest(i, -1, int(i[4:]))), True)
    phase("unpublish", unpublish)
    phase("cold", lambda: wave("cold", ids, lambda i: guest(i, -2, int(i[4:]))), True)
    phase(
        "retire",
        lambda: wave("delete", ids[1:], delete) if options.count > 1 else None,
        True,
    )
    phase("publish1", lambda: checkpoint("fork1", "G1"))
    phase("change", lambda: guest("fork1", 137, 137), True)
    phase("publish2", lambda: checkpoint("fork1", "G2"))
    phase("delete", lambda: delete("fork1"), True)
    phase("gc0", cleanold)
    for g, seed in [("G1", 1), ("G2", 137)]:
        phase("restore" + g, lambda: restore("verify", g), True)
        phase("verify" + g, lambda: guest("verify", -3, seed), True)
        phase("delete" + g, lambda: delete("verify"), True)
        phase("gc" + g, lambda: shutil.rmtree(rw / g))
    print(
        "PASS", options.ram_mib, options.file_mib, options.count, options.hold_seconds
    )
finally:
    for i in list(active):
        try:
            delete(i)
        except Exception as e:
            print("cleanup failure", repr(e))
