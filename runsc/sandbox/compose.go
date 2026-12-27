// Copyright 2026 The gVisor Authors.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/runsc/boot"
)

type imageManifest = boot.ImageManifest
type copyStats = boot.CopyStats

type imageCopier struct {
	verifyDirFD   int
	sources       map[*os.File]*os.File
	stats         *copyStats
	buf           []byte
	data          []checkpoint.FilestoreExtent
	originalInode uint64
}

// recordData receives monotonically increasing output ranges. A coarsened
// range may include holes, but can never omit data.
func (c *imageCopier) recordData(start, end int64) {
	if n := len(c.data); n > 0 {
		last := &c.data[n-1]
		if last.Offset+last.Length == start || n == boot.MaxDataRanges {
			last.Length = end - last.Offset
			return
		}
	}
	c.data = append(c.data, checkpoint.FilestoreExtent{Offset: start, Length: end - start})
}

func unavailable(err error) bool {
	return errors.Is(err, unix.EXDEV) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL)
}

func (c *imageCopier) copySource(src *os.File) *os.File {
	if alias := c.sources[src]; alias != nil {
		return alias
	}
	return src
}

const maxCopyRange = 1 << 30

// tryRange copies a prefix without buffered I/O. The caller decides which
// bytes of the remainder actually need to be read.
func (c *imageCopier) tryRange(dst, src *os.File, out, in, n int64) (int64, error) {
	if in < 0 || out < 0 || n < 0 || in > math.MaxInt64-n || out > math.MaxInt64-n {
		return 0, fmt.Errorf("invalid checkpoint range")
	}
	start := out
	for n > 0 {
		read, write := in, out
		k, err := unix.CopyFileRange(int(src.Fd()), &read, int(dst.Fd()), &write, int(min(n, maxCopyRange)), 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil && !unavailable(err) {
			return out - start, err
		}
		if k <= 0 {
			break
		}
		n -= int64(k)
		in += int64(k)
		out += int64(k)
		c.stats.RangeCopied += int64(k)
	}
	return out - start, nil
}

// copyAt is called only on distinct regular files with explicit offsets.
func (c *imageCopier) copyAt(dst, src *os.File, out, in, n int64) error {
	src = c.copySource(src)
	done, err := c.tryRange(dst, src, out, in, n)
	if err != nil || done == n {
		return err
	}
	return c.bufferedAt(dst, src, out+done, in+done, n-done)
}

func (c *imageCopier) bufferedAt(dst, src *os.File, out, in, n int64) error {
	// Size fallback buffers for bulk transfers only when needed.
	if n > 0 && int64(len(c.buf)) < min(n, 4<<20) {
		c.buf = make([]byte, max(256<<10, min(n, 4<<20)))
	}
	for n > 0 {
		b := c.buf[:min(n, int64(len(c.buf)))]
		if _, err := src.ReadAt(b, in); err != nil {
			return err
		}
		if _, err := dst.WriteAt(b, out); err != nil {
			return err
		}
		k := int64(len(b))
		in += k
		out += k
		n -= k
		c.stats.Buffered += k
	}
	return nil
}

type pageDelta struct {
	Generation string `json:"generation"`
	Parent     string `json:"parent"`
	Main       int64  `json:"main_logical_bytes"`
	Runs       []struct {
		Out  int64 `json:"out_logical_off"`
		Old  int64 `json:"parent_pages_off"`
		Size int64 `json:"length"`
	} `json:"inherited"`
}

// inherited resolves this capture's immediate parent offsets into at most
// two immutable files. A flat parent is itself the candidate base. The same
// walk can materialize a complete stream when linking is unavailable.
func (d *pageDelta) inherited(head *boot.CheckpointHead, visit func(base bool, out, off, length int64) error) error {
	for _, r := range d.Runs {
		for pos := int64(0); pos < r.Size; {
			base, off, span := head.RAMBase.Resolve(r.Old + pos)
			n := min(span, r.Size-pos)
			if err := visit(base || head.RAMBase == nil, r.Out+pos, off, n); err != nil {
				return err
			}
			pos += n
		}
	}
	return nil
}

// linkBase only publishes a self-contained image. The exact index is
// bounded; coarsening it would expose stale pages. Fall back to the flat
// layout if fragmented, reordered or no longer linkable.
func (c *imageCopier) linkBase(out string, d *pageDelta, head *boot.CheckpointHead) (*checkpoint.RAMBase, error) {
	if len(d.Runs) == 0 {
		return nil, nil
	}
	src := c.copySource(head.BaseFile())
	st, err := src.Stat()
	if err != nil {
		return nil, err
	}
	b := &checkpoint.RAMBase{Size: st.Size()}
	err = d.inherited(head, func(base bool, out, off, length int64) error {
		if !base {
			return nil
		}
		if n := len(b.Runs); n > 0 {
			last := &b.Runs[n-1]
			if last.Out+last.Length == out && last.Off+last.Length == off {
				last.Length += length
				return nil
			}
			if n == checkpoint.MaxBaseRuns || off < last.Off+last.Length {
				return errFlattenRAM
			}
		}
		b.Runs = append(b.Runs, checkpoint.BaseRun{Out: out, Off: off, Length: length, Delta: out - b.Bytes()})
		return nil
	})
	if err == errFlattenRAM || len(b.Runs) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := b.Validate(d.Main); err != nil {
		return nil, err
	}
	id, err := linkInput(src, filepath.Join(out, "pages.base"))
	if err != nil || id == nil {
		return nil, err
	}
	return b, nil
}

var errFlattenRAM = errors.New("RAM base index cannot represent inherited ranges")

func (c *imageCopier) pages(out string, packed, side *os.File, head *boot.CheckpointHead, im *imageManifest, disposable bool) error {
	st, err := packed.Stat()
	if err != nil {
		return err
	}
	var d pageDelta
	if err := d.readFrom(side, side.Name(), st.Size()); err != nil {
		return err
	}
	if d.Generation != im.Generation || (d.Parent != "" && d.Parent != head.Generation) {
		return fmt.Errorf("memory capture generation mismatch")
	}
	im.MainBytes = d.Main
	c.stats.Captured = st.Size()
	for _, r := range d.Runs {
		if r.Old > head.MainBytes || r.Size > head.MainBytes-r.Old || len(head.Files) == 0 {
			return fmt.Errorf("inherited range outside checkpoint parent")
		}
		c.stats.Inherited += r.Size
	}
	if st.Size() > math.MaxInt64-c.stats.Inherited {
		return fmt.Errorf("checkpoint size overflow")
	}
	im.PagesBytes = st.Size() + c.stats.Inherited
	// With no inherited runs the private capture is already the complete
	// output, including the private tail. Moving its inode retains the page
	// cache. Never consume the replay inputs of a stopping checkpoint.
	if disposable && len(d.Runs) == 0 {
		moved, err := moveCapture(packed, st, filepath.Join(out, "pages.img"))
		if err != nil {
			return err
		}
		if moved {
			c.stats.Moved = st.Size()
			return nil
		}
	}
	im.RAMBase, err = c.linkBase(out, &d, head)
	if err != nil {
		return err
	}
	if im.RAMBase != nil {
		im.Version = 3
		im.PagesBytes -= im.RAMBase.Bytes()
	}
	return writeImageFile(out, "pages.img", func(dst *os.File) error {
		if err := dst.Truncate(im.PagesBytes); err != nil {
			return err
		}
		// Emit a dense stream. Skip linked bytes entirely, even between
		// consecutive pieces of the capture. Only surviving old delta
		// bytes interrupt a sequential copy from packed.
		var in, out, skipped int64
		if err := d.inherited(head, func(base bool, logical, off, n int64) error {
			src := head.Files[0]
			if base {
				if im.RAMBase != nil {
					skipped += n
					return nil
				}
				src = head.BaseFile()
			}
			gap := logical - skipped - out
			if err := c.copyAt(dst, packed, out, in, gap); err != nil {
				return err
			}
			in += gap
			out += gap + n
			return c.copyAt(dst, src, out-n, off, n)
		}); err != nil {
			return err
		}
		if im.PagesBytes-out != st.Size()-in {
			return fmt.Errorf("checkpoint RAM stream length mismatch")
		}
		// The trailing private MemoryFiles are packed after the main stream.
		return c.copyAt(dst, packed, out, in, st.Size()-in)
	})
}

// moveCapture consumes only a finished, private online scratch file.
// Keep exclusive creation and the same file sync as writeImageFile.
// A failed save discards this transaction and leaves the old head intact.
func moveCapture(src *os.File, st os.FileInfo, path string) (bool, error) {
	if !st.Mode().IsRegular() {
		return false, fmt.Errorf("expected regular packed stream")
	}
	err := unix.Renameat2(unix.AT_FDCWD, src.Name(), unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
	if unavailable(err) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	moved, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !os.SameFile(st, moved) || !moved.Mode().IsRegular() || moved.Size() != st.Size() {
		return false, fmt.Errorf("capture changed during move")
	}
	if moved.Mode().Perm() != 0600 {
		if err := src.Chmod(0600); err != nil {
			return false, err
		}
	}
	return true, src.Sync()
}

func readFrozen(side *os.File) (*checkpoint.FilestoreSidecarEntry, error) {
	var sc checkpoint.FilestoreSidecar
	if err := json.NewDecoder(io.NewSectionReader(side, 0, math.MaxInt64)).Decode(&sc); err != nil {
		return nil, err
	}
	if len(sc.Filestores) == 0 {
		return nil, nil
	}
	if len(sc.Filestores) != 1 {
		return nil, fmt.Errorf("expected a single root filestore")
	}
	e := &sc.Filestores[0]
	if e.ResourcePath != "/" || e.File != "filestore-0" || e.SizeBytes > math.MaxInt64 {
		return nil, fmt.Errorf("invalid frozen root")
	}
	return e, nil
}

// owned describes what must come from the local frozen inode. In particular,
// a hole in an owned range is a zero, not permission to inherit stale bytes.
func owned(e *checkpoint.FilestoreSidecarEntry, origin *os.File, originalInode uint64) ([]checkpoint.FilestoreExtent, error) {
	if origin == nil {
		if e.Delta != nil {
			return nil, fmt.Errorf("missing filestore origin")
		}
		return []checkpoint.FilestoreExtent{{Length: int64(e.SizeBytes)}}, nil
	}
	if e.Delta == nil || e.Delta.Frozen == nil {
		return nil, fmt.Errorf("missing frozen layer")
	}
	f := e.Delta.Frozen
	var st unix.Stat_t
	if err := unix.Fstat(int(origin.Fd()), &st); err != nil {
		return nil, err
	}
	fp, err := checkpoint.FingerprintReaderAt(origin, st.Size)
	if err != nil {
		return nil, err
	}
	if originalInode == 0 {
		originalInode = st.Ino
	}
	if f.SnapshotID == "" || f.BaseSize != st.Size || f.BaseInode != originalInode || f.BaseFingerprint != fp {
		return nil, fmt.Errorf("filestore origin mismatch")
	}
	if err := checkpoint.ValidateFilestoreExtents(f.LocalRanges, e.SizeBytes); err != nil {
		return nil, err
	}
	return f.LocalRanges, nil
}

func (c *imageCopier) root(dst, local *os.File, e *checkpoint.FilestoreSidecarEntry, head *boot.CheckpointHead) error {
	size := int64(e.SizeBytes)
	st, err := local.Stat()
	if err != nil {
		return err
	}
	if st.Size() != size {
		return fmt.Errorf("wrong frozen size")
	}
	return c.composeRoot(dst, local, e, head)
}

// rootBase selects a copy source for bytes whose logical value comes from
// the lazy origin. The previously published root has the same value only
// within its old size and outside its old upper, including owned holes.
type rootBase struct {
	origin, published *os.File
	size              int64
	owned             []checkpoint.FilestoreExtent
}

func previousRoot(head *boot.CheckpointHead) (rootBase, error) {
	var b rootBase
	if head.Origin {
		b.origin = head.Files[len(head.Files)-1]
	}
	if !head.Frozen {
		// First save after restore, or replay without the previous upper.
		return b, nil
	}
	prev, err := readFrozen(head.Files[3])
	if err != nil {
		return b, err
	}
	if prev == nil {
		return b, fmt.Errorf("missing previous root manifest")
	}
	b.published = head.Files[1]
	b.size = int64(prev.SizeBytes)
	b.owned, err = owned(prev, b.origin, 0)
	return b, err
}

// walkGap consumes ascending intervals. Prefer this sandbox's complete head
// over the shared origin, without changing the Sentry's lazy read descriptor.
func (b *rootBase) walkGap(start, end int64, emit func(*os.File, int64, int64) error) error {
	for start < end {
		src, limit := b.origin, end
		if start < b.size {
			src, limit = b.published, min(end, b.size)
			for len(b.owned) > 0 && b.owned[0].Offset+b.owned[0].Length <= start {
				b.owned = b.owned[1:]
			}
			if len(b.owned) > 0 {
				r := b.owned[0]
				if start < r.Offset {
					limit = min(limit, r.Offset)
				} else {
					src, limit = b.origin, min(limit, r.Offset+r.Length)
				}
			}
		}
		if err := emit(src, start, limit); err != nil {
			return err
		}
		start = limit
	}
	return nil
}

type rootRun struct {
	src        *os.File
	start, end int64
}

// Copy a continuous stretch of the baseline once, then overlay the local
// changes. Never bridge a hole or a change of baseline. Only range copies
// may cover an overwritten gap: buffered recovery reads exactly the missing
// inherited bytes, even when a short copy stopped inside such a gap.
func (c *imageCopier) copyRootRuns(dst, local *os.File, runs []rootRun) error {
	for len(runs) > 0 {
		first := runs[0]
		if first.src == local {
			if err := c.copyAt(dst, local, first.start, first.start, first.end-first.start); err != nil {
				return err
			}
			runs = runs[1:]
			continue
		}
		last := 0
		for i := 1; i < len(runs) && runs[i].start == runs[i-1].end; i++ {
			if runs[i].src == first.src {
				last = i
			} else if runs[i].src != local || runs[i].end-runs[i].start > 256<<10 {
				// Let a large private write use its own range copy.
				break
			}
		}
		src := c.copySource(first.src)
		done, err := c.tryRange(dst, src, first.start, first.start, runs[last].end-first.start)
		if err != nil {
			return err
		}
		for _, r := range runs[:last+1] {
			if r.src == local {
				if err := c.bufferedAt(dst, local, r.start, r.start, r.end-r.start); err != nil {
					return err
				}
			} else if off := max(r.start, first.start+done); off < r.end {
				if err := c.bufferedAt(dst, src, off, off, r.end-off); err != nil {
					return err
				}
			}
		}
		runs = runs[last+1:]
	}
	return nil
}

func (c *imageCopier) composeRoot(dst, local *os.File, e *checkpoint.FilestoreSidecarEntry, head *boot.CheckpointHead) error {
	size := int64(e.SizeBytes)
	base, err := previousRoot(head)
	if err != nil {
		return err
	}
	ranges, err := owned(e, base.origin, c.originalInode)
	if err != nil {
		return err
	}
	// The gap and upper walks have independent cursors over the same map.
	previous := base.owned
	if err := dst.Truncate(size); err != nil {
		return err
	}
	// Start with a sparse file. Emit only known data, leaving owned holes
	// empty even if the previous root had data there.
	c.data = []checkpoint.FilestoreExtent{}
	// Keep up to four alternating inherited/local pairs together. Copying
	// an entire fragmented file before its first overwrite can make a
	// backing store compact the whole file for a few scattered writes.
	var batch [8]rootRun
	runs := batch[:0]
	emit := func(src *os.File, start, end int64) error {
		c.recordData(start, end)
		if src == local {
			c.stats.RootWritten += end - start
		} else {
			c.stats.RootInherited += end - start
		}
		if n := len(runs); n > 0 && runs[n-1].src == src && runs[n-1].end == start {
			runs[n-1].end = end
			return nil
		}
		if len(runs) == cap(runs) {
			if err := c.copyRootRuns(dst, local, runs); err != nil {
				return err
			}
			runs = runs[:0]
		}
		runs = append(runs, rootRun{src, start, end})
		return nil
	}
	remaining := head.OriginData
	var pos int64
	gap := func(end int64) error {
		for len(remaining) > 0 && remaining[0].Offset < end {
			r := remaining[0]
			lo, hi := max(pos, r.Offset), min(end, r.Offset+r.Length)
			if lo < hi {
				if err := base.walkGap(lo, hi, emit); err != nil {
					return err
				}
			}
			if r.Offset+r.Length > end {
				break
			}
			remaining = remaining[1:]
		}
		return nil
	}
	// Read local data in batches, classify at page granularity and send
	// contiguous spans from a single source as one range operation.
	var cur, old []byte
	var shared []frozenSpan
	if len(previous) > 0 {
		shared = sharedFrozen(local, head.Files[2])
	}
	for _, r := range ranges {
		if err := gap(r.Offset); err != nil {
			return err
		}
		pos = r.Offset + r.Length
		err := checkpoint.ForEachData(local, r.Offset, pos, func(off, end int64) error {
			for off < end {
				for len(previous) > 0 && previous[0].Offset+previous[0].Length <= off {
					previous = previous[1:]
				}
				if len(previous) == 0 {
					return emit(local, off, end)
				}
				if previous[0].Offset > off {
					to := min(previous[0].Offset, end)
					if err := emit(local, off, to); err != nil {
						return err
					}
					off = to
					continue
				}
				p := previous[0]
				// Limit the fast path to data owned by both generations.
				limit := min(end, p.Offset+p.Length)
				for len(shared) > 0 && shared[0].end <= off {
					shared = shared[1:]
				}
				if len(shared) > 0 {
					span := shared[0]
					if span.start <= off {
						to := min(limit, span.end)
						if err := emit(head.Files[1], off, to); err != nil {
							return err
						}
						c.stats.RootShared += to - off
						off = to
						continue
					}
					limit = min(limit, span.start)
				}
				if cur == nil {
					cur, old = make([]byte, 256<<10), make([]byte, 256<<10)
				}
				n := min(limit-off, int64(len(cur)))
				c.stats.RootCompared += n
				if _, err := local.ReadAt(cur[:n], off); err != nil {
					return err
				}
				if _, err := head.Files[2].ReadAt(old[:n], off); err != nil {
					return err
				}
				if bytes.Equal(cur[:n], old[:n]) {
					if err := emit(head.Files[1], off, off+n); err != nil {
						return err
					}
				} else {
					for i := int64(0); i < n; i += checkpointPageSize {
						next := min(i+checkpointPageSize, n)
						src := local
						if bytes.Equal(cur[i:next], old[i:next]) {
							src = head.Files[1]
						}
						if err := emit(src, off+i, off+next); err != nil {
							return err
						}
					}
				}
				off += n
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if err := gap(size); err != nil {
		return err
	}
	if err := c.copyRootRuns(dst, local, runs); err != nil {
		return err
	}
	return c.verifyComposedRoot(dst, e)
}

func (c *imageCopier) verifyComposedRoot(dst *os.File, e *checkpoint.FilestoreSidecarEntry) error {
	if c.verifyDirFD != 0 {
		if err := dst.Sync(); err != nil {
			return err
		}
		name := filepath.Base(filepath.Dir(dst.Name()))
		dir, err := unix.Openat(c.verifyDirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer unix.Close(dir)
		fd, err := unix.Openat(dir, "filestore-0", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		view := os.NewFile(uintptr(fd), "filestore-0")
		defer view.Close()
		id, err := sourceIdentity(view)
		if err != nil || id.Size != int64(e.SizeBytes) {
			return fmt.Errorf("invalid verification file")
		}
		// The verifier reads only two fingerprint blocks from this fresh FD.
		// Avoid speculative reads of intervening immutable data.
		_ = unix.Fadvise(fd, 0, 0, unix.FADV_RANDOM)
		dst = view
	}
	fp, err := checkpoint.FingerprintFile(dst)
	if err != nil {
		return err
	}
	if fp != e.Fingerprint {
		return fmt.Errorf("composed root fingerprint mismatch")
	}
	e.Delta = nil
	return nil
}

// writeImageFile completes all output writers before directory publication.
func writeImageFile(dir, name string, write func(*os.File) error) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = write(f); err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
