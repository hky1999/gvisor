// Copyright 2026 The gVisor Authors.
// SPDX-License-Identifier: Apache-2.0

package stateio

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

func openPageFile(t *testing.T, path string, data []byte) int32 {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	return int32(fd)
}

func TestFDReaderRAMBase(t *testing.T) {
	const p = 4096
	dir := t.TempDir()
	makePages := func(pattern string) []byte {
		var data []byte
		for i := range len(pattern) {
			data = append(data, bytes.Repeat([]byte{pattern[i]}, p)...)
		}
		return data
	}
	delta := openPageFile(t, filepath.Join(dir, "pages.img"), makePages("ace"))
	parent := openPageFile(t, filepath.Join(dir, "pages.base"), makePages("b---d"))
	r := NewFDReader(delta, 6*p, 4, 2)
	defer r.Close()
	if err := r.SetRAMBase(parent, &checkpoint.RAMBase{
		Size: 5 * p,
		Runs: []checkpoint.BaseRun{{Out: p, Off: 0, Length: p, Delta: p}, {Out: 3 * p, Off: 4 * p, Length: p, Delta: 2 * p}},
	}, 4*p); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := r.ParentMapping(p, p); ok {
		t.Fatal("mapped before enabling parent mappings")
	}
	if err := r.EnableParentMapping(); err != nil {
		t.Fatal(err)
	}
	if fd, off, ok := r.ParentMapping(3*p, p); !ok || fd != int(parent) || off != 4*p {
		t.Fatalf("base mapping = %d:%d, ok=%v", fd, off, ok)
	}
	if fd, off, ok := r.ParentMapping(2*p, p); !ok || fd != int(delta) || off != p {
		t.Fatalf("private mapping = %d:%d, ok=%v", fd, off, ok)
	}
	for _, off := range []uint64{0, p, 4 * p} {
		if _, _, ok := r.ParentMapping(off, 2*p); ok {
			t.Fatalf("accepted mixed or out-of-bounds mapping at %d", off)
		}
	}
	// Exercise both kinds of split, including a source transition in the
	// middle of an iovec. Each operation must complete exactly once.
	want := makePages("abcde")
	got, vec := make([]byte, len(want)), make([]byte, len(want))
	iovs := [...]unix.Iovec{
		{Base: &vec[0], Len: p / 2},
		{Base: &vec[p/2], Len: 3 * p / 2},
		{Base: &vec[2*p], Len: 3 * p},
	}
	before := iovs
	r.AddRead(0, 0, nil, memmap.FileRange{}, got)
	r.AddReadv(1, 0, uint64(len(vec)), nil, nil, iovs[:])
	cs, err := r.Wait(nil, 2)
	if err != nil || len(cs) != 2 || cs[0].ID == cs[1].ID {
		t.Fatalf("completions = %+v, err = %v", cs, err)
	}
	for _, c := range cs {
		if c.Err != nil || c.N != uint64(len(want)) {
			t.Errorf("short completion: %+v", c)
		}
	}
	if iovs != before || !bytes.Equal(got, want) || !bytes.Equal(vec, want) {
		t.Error("read altered iovecs or returned incorrect bytes")
	}

	// After a whole base page, the final delta read can itself be short.
	r.AddRead(1, 3*p, nil, memmap.FileRange{}, got[:3*p])
	cs, err = r.Wait(nil, 1)
	if err != nil || len(cs) != 1 || cs[0].N != 2*p || cs[0].Err != io.EOF {
		t.Fatalf("short read = %+v, err = %v", cs, err)
	}
}

func TestFDReaderRejectInvalidRAMBase(t *testing.T) {
	dir := t.TempDir()
	fd := openPageFile(t, filepath.Join(dir, "delta"), make([]byte, 4096))
	r := NewFDReader(fd, 4096, 1, 1)
	defer r.Close()
	base := &checkpoint.RAMBase{Size: 4096, Runs: []checkpoint.BaseRun{{Length: 4096}}}
	if err := r.SetRAMBase(fd, base, 4096); err == nil {
		t.Fatal("accepted the delta as its own base")
	}
	parent := openPageFile(t, filepath.Join(dir, "base"), make([]byte, 8192))
	defer unix.Close(int(parent))
	if err := r.SetRAMBase(parent, base, 4096); err == nil {
		t.Fatal("accepted the wrong base size")
	}
	base.Size = 8192
	if err := r.SetRAMBase(parent, base, 3*4096); err == nil {
		t.Fatal("accepted a truncated delta")
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(parent), &st); err != nil {
		t.Fatalf("failed SetRAMBase consumed caller's fd: %v", err)
	}
}
