// Copyright 2026 The gVisor Authors.
// SPDX-License-Identifier: Apache-2.0

package checkpoint

import (
	"fmt"
	"math"
	"sort"
)

// MaxBaseRuns bounds the index in both the manifest and the control RPC.
const MaxBaseRuns = 1024

// RAMBase maps ranges of a logical pages stream to one immutable base file.
// All other bytes are packed in order into pages.img.
type RAMBase struct {
	Size int64     `json:"size"`
	Runs []BaseRun `json:"runs"`
}

// BaseRun maps [Out, Out+Length) to [Off, Off+Length) in the base.
// Delta is the byte count in pages.img before this run. Omitting zero
// pages or freeing pages can change Out relative to Off.
type BaseRun struct {
	Out    int64 `json:"out"`
	Off    int64 `json:"off"`
	Length int64 `json:"length"`
	Delta  int64 `json:"delta"`
}

// Bytes returns the amount omitted from pages.img for a validated index.
func (b *RAMBase) Bytes() int64 {
	if b == nil || len(b.Runs) == 0 {
		return 0
	}
	last := b.Runs[len(b.Runs)-1]
	return last.Out + last.Length - last.Delta
}

// Validate checks both coordinate spaces. The private MemoryFile tail must
// always come from the current capture, outside [0, mainBytes).
func (b *RAMBase) Validate(mainBytes int64) error {
	if b == nil {
		return nil
	}
	if mainBytes <= 0 || b.Size <= 0 || (mainBytes|b.Size)%4096 != 0 || len(b.Runs) == 0 || len(b.Runs) > MaxBaseRuns {
		return fmt.Errorf("invalid RAM base size or run count")
	}
	var out, off, covered int64
	for i, r := range b.Runs {
		if r.Out < out || r.Off < off || r.Length <= 0 || r.Delta != r.Out-covered || (r.Out|r.Off|r.Length)%4096 != 0 ||
			r.Length > mainBytes-r.Out || r.Length > b.Size-r.Off {
			return fmt.Errorf("invalid RAM base range %d", i)
		}
		out, off = r.Out+r.Length, r.Off+r.Length
		covered += r.Length
	}
	return nil
}

// Resolve returns the source and the maximum contiguous span from logical
// offset off. A nil index is a complete, flat pages.img. The caller must
// validate b and bound reads by the logical stream length.
func (b *RAMBase) Resolve(off int64) (base bool, physical int64, length int64) {
	if b != nil {
		i := sort.Search(len(b.Runs), func(i int) bool {
			r := b.Runs[i]
			return r.Out+r.Length > off
		})
		if i < len(b.Runs) {
			r := b.Runs[i]
			if off < r.Out {
				return false, r.Delta - (r.Out - off), r.Out - off
			}
			return true, r.Off + (off - r.Out), r.Length - (off - r.Out)
		}
	}
	return false, off - b.Bytes(), math.MaxInt64 - off
}
