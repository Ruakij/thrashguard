// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"testing"
	"time"

	"github.com/Ruakij/thrashguard/internal/cgroup"
)

const (
	mib   = 1 << 20
	limit = 50 * mib
	page  = 4096
)

var (
	t0     = time.Unix(1_000_000, 0)
	params = Params{Window: 300 * time.Second, Stall: 0.10, Reread: 1.0, PageSize: page}
)

// series builds samples every 10 s. Per step the cgroup is stalled for stallUs, refaults pages and hits the
// limit hits times.
func series(steps int, stallUs, pages, hits uint64) []Sample {
	var out []Sample
	var c cgroup.Counters
	for i := 0; i <= steps; i++ {
		out = append(out, Sample{At: t0.Add(time.Duration(i) * 10 * time.Second), Counters: c})
		c.StallUs += stallUs
		c.RefaultPages += pages
		c.LimitHits += hits
	}
	return out
}

func TestEvaluate(t *testing.T) {
	// 10 s step: 2.5 s stalled is 25%. The limit holds 12800 pages, one limit per minute is 2133 pages per 10 s.
	tests := []struct {
		name      string
		s         []Sample
		covered   bool
		thrash    bool
		match     bool
		wantStall float64
	}{
		{"thrasher after the window", series(30, 2_500_000, 12_800, 5), true, true, true, 0.25},
		{"window not covered yet", series(20, 2_500_000, 12_800, 5), false, false, true, 0.25},
		{"covered at 95 percent", series(29, 2_500_000, 12_800, 5), true, true, true, 0.25},
		{"high stall but low reread", series(30, 2_500_000, 100, 5), true, false, false, 0.25},
		{"reread but no stall", series(30, 100_000, 12_800, 5), true, false, false, 0.01},
		{"reread and stall but the limit is not hit", series(30, 2_500_000, 12_800, 0), true, false, false, 0.25},
		{"stall just below the threshold", series(30, 990_000, 12_800, 5), true, false, false, 0.099},
		{"stall at the threshold", series(30, 1_000_000, 12_800, 5), true, true, true, 0.10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := Evaluate(params, limit, tt.s)
			if v.Covered != tt.covered || v.Thrash != tt.thrash || v.Match != tt.match {
				t.Fatalf("covered=%v thrash=%v match=%v, want %v %v %v (%+v)", v.Covered, v.Thrash, v.Match, tt.covered, tt.thrash, tt.match, v)
			}
			if d := v.Stall - tt.wantStall; d > 0.001 || d < -0.001 {
				t.Fatalf("stall = %v, want %v", v.Stall, tt.wantStall)
			}
		})
	}
}

func TestEvaluateRereadScalesWithWindow(t *testing.T) {
	// 12800 pages per 10 s is 6 limits per minute, whatever the span.
	v := Evaluate(params, limit, series(30, 2_500_000, 12_800, 1))
	if v.Reread < 5.9 || v.Reread > 6.1 {
		t.Fatalf("reread = %v, want about 6", v.Reread)
	}
	// A healthy database refaults 4 GiB in a window: less than one limit of 4 GiB per minute.
	v = Evaluate(params, 4096*mib, series(30, 2_500_000, 12_800, 1))
	if v.Match {
		t.Fatalf("a large limit with a small reread must not match: %+v", v)
	}
}

// The thrash that motivated the tool: a 50Mi limit that refaults about 40 limits per minute, against a healthy
// cgroup of the same size at 0.1 limit per minute.
func TestEvaluateMotivatingNumbers(t *testing.T) {
	pagesPerLimit := float64(limit / page)
	perStep := func(limitsPerMinute float64) uint64 { return uint64(limitsPerMinute * pagesPerLimit / 6) }

	v := Evaluate(params, limit, series(30, 2_500_000, perStep(40), 5))
	if !v.Thrash || v.Reread < 39 || v.Reread > 41 {
		t.Fatalf("40 limits per minute must thrash, reread about 40: %+v", v)
	}
	v = Evaluate(params, limit, series(30, 2_500_000, perStep(0.1), 5))
	if v.Match || v.Reread < 0.09 || v.Reread > 0.11 {
		t.Fatalf("0.1 limit per minute must not match, reread about 0.1: %+v", v)
	}
}

func TestEvaluateNeedsTwoSamples(t *testing.T) {
	if v := Evaluate(params, limit, series(0, 1, 1, 1)); v.Covered || v.Thrash {
		t.Fatalf("one sample judged: %+v", v)
	}
	if v := Evaluate(params, 0, series(30, 1, 1, 1)); v.Thrash {
		t.Fatalf("zero limit judged: %+v", v)
	}
}

func TestEvaluateCounterReset(t *testing.T) {
	s := series(30, 2_500_000, 12_800, 5)
	s[len(s)-1].RefaultPages = 0
	if v := Evaluate(params, limit, s); v.RefaultPages != 0 || v.Thrash {
		t.Fatalf("a counter that went backwards must count as zero: %+v", v)
	}
}

func TestTrackerKeepsOneBaselineBeyondTheWindow(t *testing.T) {
	tr := NewTracker(params.Window)
	for _, s := range series(100, 1, 1, 1) {
		tr.Add(7, s)
	}
	got := tr.Series(7)
	// 30 steps for the window plus the baseline before it, plus the newest.
	if len(got) != 31 {
		t.Fatalf("kept %d samples, want 31", len(got))
	}
	if span := got[len(got)-1].At.Sub(got[0].At); span != params.Window {
		t.Fatalf("span = %v, want %v", span, params.Window)
	}
}

func TestTrackerRetainAndReset(t *testing.T) {
	tr := NewTracker(params.Window)
	tr.Add(1, Sample{At: t0})
	tr.Add(2, Sample{At: t0})
	tr.Add(3, Sample{At: t0})
	tr.Retain(map[uint64]struct{}{1: {}, 2: {}})
	tr.Reset(2)
	if tr.Len() != 1 || len(tr.Series(1)) != 1 {
		t.Fatalf("tracker holds %d cgroups", tr.Len())
	}
}

func TestRefaultDelta(t *testing.T) {
	if got := RefaultDelta(series(30, 0, 10, 0), params.Window); got != 300 {
		t.Fatalf("delta = %d, want 300", got)
	}
	if got := RefaultDelta(series(0, 0, 10, 0), params.Window); got != 0 {
		t.Fatalf("delta of one sample = %d", got)
	}
}
