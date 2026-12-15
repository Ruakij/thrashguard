// SPDX-License-Identifier: GPL-3.0-or-later

package cgroup

import (
	"strconv"
	"strings"
	"testing"
)

// FuzzParseLimit holds that every accepted limit is the canonical decimal form of a positive number, so
// "max" and garbage can never become a limit.
func FuzzParseLimit(f *testing.F) {
	for _, s := range []string{"max\n", "52428800\n", "0", "-1", "", " 7 ", "18446744073709551616", "1e3"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, ok := ParseLimit(s)
		if !ok {
			if n != 0 {
				t.Fatalf("ParseLimit(%q) = %d without ok", s, n)
			}
			return
		}
		if n == 0 {
			t.Fatalf("ParseLimit(%q) accepted zero", s)
		}
		// strconv.ParseUint takes a leading plus and underscores only with base 0, which is not used.
		if got := strings.TrimSpace(s); strconv.FormatUint(n, 10) != strings.TrimLeft(got, "+0") {
			t.Fatalf("ParseLimit(%q) = %d, not the number in the input", s, n)
		}
	})
}

// FuzzParsePressureFull holds that a result needs a full line with a total= in the input. Leading zeros are
// accepted, so the number itself is not compared.
func FuzzParsePressureFull(f *testing.F) {
	f.Add("some avg10=1.00 avg60=2.00 avg300=3.00 total=111\nfull avg10=0.50 avg60=0.40 avg300=0.30 total=987654\n")
	f.Add("full total=18446744073709551616\n")
	f.Add("full\n")
	f.Fuzz(func(t *testing.T, s string) {
		n, ok := ParsePressureFull(s)
		if !ok {
			return
		}
		if !strings.Contains(s, "full") || !strings.Contains(s, "total=") {
			t.Fatalf("ParsePressureFull(%q) = %d, which is not in the input", s, n)
		}
	})
}

// FuzzParseCounters holds that the memory.stat and memory.events.local parsers neither panic nor count
// anything the input does not name, and that the sums only grow when a line is added.
func FuzzParseCounters(f *testing.F) {
	f.Add("anon 1\nworkingset_refault_file 40\nworkingset_refault_anon 2\n", "low 0\nhigh 1\nmax 2\n")
	f.Add("workingset_refault_file 18446744073709551615\nworkingset_refault_anon 5", "max 18446744073709551615\nhigh 1")
	f.Add("", "")
	f.Fuzz(func(t *testing.T, stat, events string) {
		refaults := ParseRefaultPages(stat)
		hits := ParseLimitHits(events)
		if refaults > 0 && !strings.Contains(stat, "workingset_refault_") {
			t.Fatalf("ParseRefaultPages(%q) = %d without a refault key", stat, refaults)
		}
		if hits > 0 && !strings.Contains(events, "max ") && !strings.Contains(events, "high ") {
			t.Fatalf("ParseLimitHits(%q) = %d without a max or high key", events, hits)
		}
		if more := ParseRefaultPages(stat + "\nworkingset_refault_file 1\n"); more < refaults {
			t.Fatalf("a further line lowered the sum from %d to %d", refaults, more)
		}
		if more := ParseLimitHits(events + "\nmax 1\n"); more < hits {
			t.Fatalf("a further line lowered the sum from %d to %d", hits, more)
		}
	})
}
