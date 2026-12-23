# Dual-client checkpoint experiment

This lab exercises standalone Systrap runsc with two independent JuiceFS
clients on a fresh, disposable volume. The standard runsc build is unchanged.
The optional [diagnostic patch](paired-fds.patch) only tests which source
descriptor a publisher uses for range copies.

Use a dedicated Linux host with root privileges, FUSE, unshare, a static
BusyBox, a static C toolchain, Python 3.10+ and JuiceFS 1.4.2. Run with the
complete runsc release directory, including its adjacent helpers. Reserve
enough local storage for the original image, two further generations, the
private live layers and temporary captures. The script creates a private
scratch directory, runs in disposable mount and PID namespaces, and leaves
logs, counters and the local database there. It uses SQLite metadata, a
local file object backend and zero client disk cache. No network or daemon
is required.

## Baseline

From the repository root, set the three variables to absolute paths. Use an
existing scratch directory on a filesystem with space for the test.

```bash
lab=tools/incremental-memory-test/dual-client
"$lab/run.sh" "$RUNSC" "$JUICEFS" "$SCRATCH"
```

The default workload uses 256 MiB of memory, a 128 MiB writable file, three
restores and a three-second hold. The large workload uses the following
arguments.

```bash
"$lab/run.sh" "$RUNSC" "$JUICEFS" "$SCRATCH" \
    --ram-mib 4096 --file-mib 10240 --count 100 --hold-seconds 600
```

The harness publishes G0 through the writable client. A single trusted
publisher retains private hard links **at publication time**. No restore
creates a shared pin. Each new instance reads 5 MiB from RAM and 5 MiB from
the file, then writes 512 KiB to each with a distinct seed. The harness holds
the instances without a checkpoint, checks the private bytes, removes the
public path, reuses the directory name, and reads previously untouched end
regions. One surviving instance publishes G1, changes both resources and
publishes G2. After collecting the retained G0, each generation is restored
and verified byte by byte. G1 is removed before the G2 restore.

This retention model assumes exclusive control over an immutable namespace.
A real store needs durable references for active readers and in-flight
publications, fencing and a recovery protocol. An arbitrary remote unlink
can invalidate the last open handle on some filesystems. This lab tests
public deletion with retained backing files.

## Optional descriptor experiment

Use a disposable **second** checkout at this revision. Apply the fixture in
that checkout and build its own release. Keep its output separate from the
baseline and any installed runtime.

```bash
git apply tools/incremental-memory-test/dual-client/paired-fds.patch
bazel build -c opt //:release
"$lab/run.sh" "$PWD/bazel-bin/release/runsc" "$JUICEFS" "$SCRATCH" \
    --paired --reject-swapped
```

The diagnostic binary is only suitable for this single-writer test. When
publishing after a restore it requires harness-supplied descriptors and
trusts the harness's registration. The fixture passes an environment value
internal to the test and inherited read-only FDs. It deliberately omits
multi-writer reference management, stopped checkpoint recovery and a
production authentication boundary. Never deploy or redistribute the
patched binary.

At G0 publication the harness checks the generation manifest in both views
and verifies hard-link identity **within each mount**. It records separate
device, inode and size tuples for each file in each view. During publication
the harness opens read-only copy sources on the destination mount. The lab
checks the committed generation, roles, descriptor modes and registered
identities. Only the composer's copy source changes. The original lazy reads
and frozen-layer validation continue to use the original files. At G2, the
RAM head is already on the publication mount and the original filesystem
backing still needs its paired source.

Use `--reject-swapped` for a negative test. It injects the filesystem FD in
the RAM slot before G1, checks the identity error and absence of a committed
image, then retries. Omit this option for performance runs. For a large
paired run add `--paired` to the large baseline command and select the
diagnostic release.

## Results and limits

- `phases.log` records nearest-rank percentiles and phase durations. The
  publication lines include individual CLI times. Phase totals can also
  include harness work.
- `timings.jsonl` records individual monotonic intervals. To measure time
  through the first real workload command, subtract the restore start from
  the read completion for the same instance. This includes a batch barrier.
  The test never calls `wait --restore`.
- `counts.jsonl` records counter differences per phase and client. FUSE
  mutations, PUT and compaction are checked separately. Namespace snapshots
  include names, inode numbers, sizes, link counts and modification times.
  The harness itself samples both clients. Reads of statistics and directory
  enumeration are visible in the counters. A missing optional metric has
  no positive observations. The initial upload and later verification
  provide positive controls for write and read counters.
- `G0.json`, `G1.json` and `G2.json` report logical composition statistics.
  A successful range copy can transfer all bytes through the kernel.
  Compare actual object GET and PUT bytes. The paired check expects each
  incremental upload to remain below the smaller workload resource.
- `usage.csv` contains monotonic time in nanoseconds, process count, summed
  RSS and PSS in KiB for the test PID namespace, including both clients.

The two clients and instances share a physical host and kernel caches.
Workloads use identical offsets and deterministic content. Measure remote
object latency, request rates and real cross-host behavior separately.
