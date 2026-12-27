// Copyright 2025 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package stateio

import (
	"errors"
	"fmt"
	"io"
	"math"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/aio"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/hostfd"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// FDReader implements AsyncReader for a host file with an optional RAM base.
type FDReader struct {
	NoRegisterClientFD

	// parentSize is positive only for explicitly enabled immutable inputs.
	parentSize   uint64
	fd           int32
	baseFD       int32
	base         *checkpoint.RAMBase
	maxReadBytes uint32
	maxRanges    uint32
	// aio.GoQueue is preferred over aio.LinuxQueue for our use cases since it
	// can allocate and zero destination pages in parallel.
	q        *aio.GoQueue
	inflight []fdRead
	cs       []aio.Completion
}

type fdRead struct {
	off   int64
	done  uint64
	total uint64
	dst   LocalClientRanges
}

// NewFDReader returns a FDReader that reads from the given host
// file descriptor. It takes ownership of the file descriptor.
//
// Note that FDReader.MaxReadBytes()/MaxRanges() may be less than the specified
// maxReadBytes/maxRanges respectively, due to implementation constraints.
//
// Preconditions:
// - maxReadBytes > 0.
// - maxRanges > 0.
// - maxParallel > 0.
func NewFDReader(fd int32, maxReadBytes uint64, maxRanges, maxParallel int) *FDReader {
	if maxReadBytes <= 0 {
		panic("invalid maxReadBytes")
	}
	if maxRanges <= 0 {
		panic("invalid maxRanges")
	}
	if maxParallel <= 0 {
		panic("invalid maxParallel")
	}
	return &FDReader{
		fd:           fd,
		maxReadBytes: uint32(min(maxReadBytes, uint64(linux.MAX_RW_COUNT))),
		maxRanges:    uint32(min(maxRanges, hostfd.MaxReadWriteIov)),
		q:            aio.NewGoQueue(maxParallel),
		inflight:     make([]fdRead, maxParallel),
		cs:           make([]aio.Completion, 0, maxParallel),
	}
}

func readOnlyPages(fd int32) (unix.Stat_t, error) {
	var st unix.Stat_t
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return st, err
	}
	if err := unix.Fstat(int(fd), &st); err != nil {
		return st, err
	}
	if flags&(unix.O_ACCMODE|unix.O_PATH) != unix.O_RDONLY || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size < 0 {
		return st, fmt.Errorf("parent pages require a read-only regular file")
	}
	return st, nil
}

// SetRAMBase attaches an immutable base to a packed delta before use.
// On success the reader owns fd and the index must remain immutable.
func (r *FDReader) SetRAMBase(fd int32, base *checkpoint.RAMBase, mainBytes int64) error {
	if base == nil || r.base != nil {
		return fmt.Errorf("missing or duplicate RAM base")
	}
	st, err := readOnlyPages(fd)
	if err != nil {
		return err
	}
	delta, err := readOnlyPages(r.fd)
	if err != nil {
		return err
	}
	if st.Size != base.Size || (st.Dev == delta.Dev && st.Ino == delta.Ino) {
		return fmt.Errorf("invalid RAM base file")
	}
	if err := base.Validate(mainBytes); err != nil {
		return err
	}
	if delta.Size < mainBytes-base.Bytes() || delta.Size > math.MaxInt64-base.Bytes() {
		return fmt.Errorf("invalid packed RAM delta size")
	}
	r.baseFD, r.base = fd, base
	return nil
}

// EnableParentMapping allows borrowing FDs for clean read-only mappings.
// Called before publishing the reader. The provider guarantees immutability
// for the lifetime of all mappings (which may outlive this reader).
func (r *FDReader) EnableParentMapping() error {
	st, err := readOnlyPages(r.fd)
	if err != nil {
		return err
	}
	r.parentSize = uint64(st.Size) + uint64(r.base.Bytes())
	return nil
}

// ParentSize returns the logical length available for read-only mappings.
func (r *FDReader) ParentSize() uint64 {
	return r.parentSize
}

// source resolves both asynchronous reads and direct guest mappings.
func (r *FDReader) source(off int64) (int32, int64, uint64) {
	fromBase, physical, length := r.base.Resolve(off)
	if fromBase {
		return r.baseFD, physical, uint64(length)
	}
	return r.fd, physical, uint64(length)
}

// ParentMapping borrows a read-only FD for one contiguous physical range.
// The caller must exclude Close while using the descriptor.
func (r *FDReader) ParentMapping(off, length uint64) (int, uint64, bool) {
	if off >= r.parentSize || length > r.parentSize-off {
		return -1, 0, false
	}
	fd, pos, span := r.source(int64(off))
	return int(fd), uint64(pos), length <= span
}

// Close implements AsyncReader.Close.
func (r *FDReader) Close() error {
	r.q.Destroy()
	if r.base != nil {
		return errors.Join(unix.Close(int(r.fd)), unix.Close(int(r.baseFD)))
	}
	return unix.Close(int(r.fd))
}

// MaxReadBytes implements AsyncReader.MaxReadBytes.
func (r *FDReader) MaxReadBytes() uint64 {
	return uint64(r.maxReadBytes)
}

// MaxRanges implements AsyncReader.MaxRanges.
func (r *FDReader) MaxRanges() int {
	return int(r.maxRanges)
}

// MaxParallel implements AsyncReader.MaxParallel.
func (r *FDReader) MaxParallel() int {
	return len(r.inflight)
}

// AddRead implements AsyncReader.AddRead.
func (r *FDReader) AddRead(id int, off int64, _ DestinationFile, _ memmap.FileRange, dstMap []byte) {
	r.inflight[id] = fdRead{
		off:   off,
		total: uint64(len(dstMap)),
		dst:   LocalClientMapping(dstMap),
	}
	r.submit(id)
}

// AddReadv implements AsyncReader.AddReadv.
func (r *FDReader) AddReadv(id int, off int64, total uint64, _ DestinationFile, _ []memmap.FileRange, dstMaps []unix.Iovec) {
	r.inflight[id] = fdRead{
		off:   off,
		total: total,
		dst:   LocalClientMappings(dstMaps),
	}
	r.submit(id)
}

// submit queues at most one physical read per logical request. Wait handles
// layer boundaries exactly like short reads, keeping the queue depth bounded.
func (r *FDReader) submit(id int) {
	op := &r.inflight[id]
	fd, off, span := r.source(op.off)
	if m := op.dst.Mapping; m != nil {
		aio.Read(r.q, uint64(id), fd, off, m[:min(span, uint64(len(m)))])
		return
	}
	iovs := op.dst.Iovecs
	if op.total-op.done > span {
		// Never modify the caller's iovecs. Submit a whole prefix or, if
		// even the first iovec straddles the boundary, part of that iovec.
		for i, iv := range iovs {
			if iv.Len > span {
				if i == 0 {
					aio.Read(r.q, uint64(id), fd, off, SliceFromIovec(iv)[:span])
					return
				}
				iovs = iovs[:i]
				break
			}
			span -= iv.Len
		}
	}
	aio.Readv(r.q, uint64(id), fd, off, iovs)
}

// Wait implements AsyncReader.Wait.
func (r *FDReader) Wait(cs []Completion, minCompletions int) ([]Completion, error) {
retry:
	numCompletions := 0
	aioCS, err := r.q.Wait(r.cs, minCompletions)
	for _, aioC := range aioCS {
		id := int(aioC.ID)
		inflight := &r.inflight[id]
		switch {
		case aioC.Result < 0:
			cs = append(cs, Completion{
				ID:  id,
				N:   inflight.done,
				Err: aioC.Err(),
			})
			numCompletions++
		case aioC.Result == 0:
			cs = append(cs, Completion{
				ID:  id,
				N:   inflight.done,
				Err: io.EOF,
			})
			numCompletions++
		default:
			n := uint64(aioC.Result)
			done := inflight.done + n
			if done == inflight.total {
				cs = append(cs, Completion{
					ID: id,
					N:  done,
				})
				numCompletions++
			} else {
				// Need to continue the read to get a full read or error.
				inflight.off += int64(n)
				inflight.done = done
				inflight.dst = inflight.dst.DropFirst(n)
				r.submit(id)
				// Since r.q is an aio.GoQueue, aio.Read/Readv() =>
				// aio.GoQueue.Add() allows the enqueued read to execute
				// immediately, so we don't need to call r.q.Wait() again
				// unless we no longer have enough completions.
			}
		}
	}
	if numCompletions < minCompletions {
		minCompletions -= numCompletions
		goto retry
	}
	return cs, err
}
