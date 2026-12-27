// Copyright 2026 The gVisor Authors.
// SPDX-License-Identifier: Apache-2.0

package checkpoint

import (
	"math"
	"testing"
)

func TestRAMBaseResolve(t *testing.T) {
	const p = 4096
	b := &RAMBase{Size: 5 * p, Runs: []BaseRun{{p, 0, p, p}, {2 * p, 3 * p, 2 * p, p}}}
	if err := b.Validate(4 * p); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		off  int64
		base bool
		pos  int64
		n    int64
	}{
		{0, false, 0, p},
		{p + 1, true, 1, p - 1},
		{2 * p, true, 3 * p, 2 * p},
		{4 * p, false, p, math.MaxInt64 - 4*p},
	} {
		if base, pos, n := b.Resolve(tc.off); base != tc.base || pos != tc.pos || n != tc.n {
			t.Errorf("Resolve(%d) = (%t,%d,%d), want (%t,%d,%d)", tc.off, base, pos, n, tc.base, tc.pos, tc.n)
		}
	}
}

func TestRAMBaseRejectInvalid(t *testing.T) {
	const p = 4096
	for _, runs := range [][]BaseRun{
		nil,
		{{0, 0, 0, 0}},
		{{0, -p, p, 0}},
		{{0, 0, -p, 0}},
		{{p, 1, p, p}},
		{{p, 0, p, 0}},
		{{0, 0, p, 0}, {2 * p, p, p, 2 * p}},
		{{0, 0, p - 1, 0}},
		{{p, 0, 2 * p, p}, {2 * p, 2 * p, p, 0}},
		{{0, p, 2 * p, 0}, {2 * p, 2 * p, p, 0}},
		{{3 * p, 0, 2 * p, 3 * p}},
		{{0, 4 * p, 2 * p, 0}},
		{{0, math.MaxInt64 - p + 1, p, 0}},
		{{math.MaxInt64 - p + 1, 0, p, 0}},
	} {
		if err := (&RAMBase{Size: 5 * p, Runs: runs}).Validate(4 * p); err == nil {
			t.Errorf("accepted invalid base runs %+v", runs)
		}
	}
	limit := &RAMBase{Size: (MaxBaseRuns + 1) * p}
	for i := int64(0); i < limit.Size; i += p {
		limit.Runs = append(limit.Runs, BaseRun{i, i, p, 0})
	}
	if err := limit.Validate(limit.Size); err == nil {
		t.Error("accepted too many runs")
	}
}
