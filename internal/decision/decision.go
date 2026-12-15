// SPDX-License-Identifier: GPL-3.0-or-later

// Package decision holds the window math: it decides from the samples of one cgroup whether the cgroup
// thrashes inside its memory limit. It reads no files and has no clock.
package decision

import (
	"time"

	"github.com/Ruakij/thrashguard/internal/cgroup"
)

// MinCoverage is the share of the window that the samples of one cgroup must span before it can be judged.
const MinCoverage = 0.95

// Sample is the state of one cgroup at one moment.
type Sample struct {
	At time.Time
	cgroup.Counters
}

// Params are the thresholds.
type Params struct {
	// Window is the length of the sliding window.
	Window time.Duration
	// Stall is the least share (0..1) of the window in which all tasks were stalled on memory.
	Stall float64
	// Reread is the least number of limits' worth of refaulted pages per minute.
	Reread float64
	// PageSize converts refaulted pages to bytes.
	PageSize uint64
}

// Verdict is the outcome of Evaluate.
type Verdict struct {
	// Span is the time between the baseline and the newest sample.
	Span time.Duration
	// Covered is true when Span reaches MinCoverage of the window.
	Covered bool
	// Stall is the share of Span with all tasks stalled on memory.
	Stall float64
	// Reread is the refaulted memory per minute, in multiples of the limit.
	Reread       float64
	RefaultPages uint64
	LimitHits    uint64
	// Match is true when all three conditions hold, whatever the coverage.
	Match bool
	// Thrash is Match on a covered window.
	Thrash bool
}

// baseline picks the sample the newest one is compared with: the newest one that is at least a window
// older, or the oldest one when the history is shorter than that.
func baseline(s []Sample, window time.Duration) Sample {
	cur := s[len(s)-1]
	for i := len(s) - 2; i >= 0; i-- {
		if cur.At.Sub(s[i].At) >= window {
			return s[i]
		}
	}
	return s[0]
}

func sub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// Evaluate judges a cgroup with the given limit in bytes. Samples are ordered oldest first and all belong
// to the same cgroup ID.
func Evaluate(p Params, limit uint64, s []Sample) Verdict {
	if len(s) < 2 || limit == 0 {
		return Verdict{}
	}
	cur, base := s[len(s)-1], baseline(s, p.Window)
	v := Verdict{Span: cur.At.Sub(base.At)}
	if v.Span <= 0 {
		return Verdict{}
	}
	v.Covered = v.Span.Seconds() >= MinCoverage*p.Window.Seconds()
	v.Stall = float64(sub(cur.StallUs, base.StallUs)) / float64(v.Span.Microseconds())
	v.RefaultPages = sub(cur.RefaultPages, base.RefaultPages)
	v.LimitHits = sub(cur.LimitHits, base.LimitHits)
	v.Reread = float64(v.RefaultPages) * float64(p.PageSize) / float64(limit) / v.Span.Minutes()
	v.Match = v.Stall >= p.Stall && v.Reread >= p.Reread && v.LimitHits > 0
	v.Thrash = v.Covered && v.Match
	return v
}

// RefaultDelta is the number of pages refaulted over the window, to rank cgroups below a limited one.
func RefaultDelta(s []Sample, window time.Duration) uint64 {
	if len(s) < 2 {
		return 0
	}
	return sub(s[len(s)-1].RefaultPages, baseline(s, window).RefaultPages)
}

// Tracker keeps the samples of every cgroup, keyed by cgroup ID.
type Tracker struct {
	window time.Duration
	series map[uint64][]Sample
}

// NewTracker returns a tracker that keeps one window of history.
func NewTracker(window time.Duration) *Tracker {
	return &Tracker{window: window, series: map[uint64][]Sample{}}
}

// Add appends a sample and drops the history that no sample of the window needs as baseline any more.
func (t *Tracker) Add(id uint64, s Sample) {
	cur := t.series[id]
	cur = append(cur, s)
	drop := 0
	for drop+1 < len(cur) && s.At.Sub(cur[drop+1].At) >= t.window {
		drop++
	}
	if drop > 0 {
		cur = cur[:copy(cur, cur[drop:])]
	}
	t.series[id] = cur
}

// Series returns the samples of a cgroup, oldest first.
func (t *Tracker) Series(id uint64) []Sample { return t.series[id] }

// Reset forgets a cgroup, so it earns a new window.
func (t *Tracker) Reset(id uint64) { delete(t.series, id) }

// Retain forgets every cgroup whose ID is not in keep.
func (t *Tracker) Retain(keep map[uint64]struct{}) {
	for id := range t.series {
		if _, ok := keep[id]; !ok {
			delete(t.series, id)
		}
	}
}

// Len is the number of cgroups tracked.
func (t *Tracker) Len() int { return len(t.series) }
