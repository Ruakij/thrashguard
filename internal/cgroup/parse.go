// SPDX-License-Identifier: GPL-3.0-or-later

// Package cgroup reads the cgroup v2 files the guard needs and lists the cgroup tree.
package cgroup

import (
	"strconv"
	"strings"
)

// Counters are the cumulative values of one cgroup that the decision is based on.
type Counters struct {
	// StallUs is the total time in microseconds in which all tasks of the cgroup were stalled on memory
	// (the "full" line of memory.pressure).
	StallUs uint64
	// RefaultPages counts pages that were reclaimed and read in again although they belonged to the
	// working set (workingset_refault_file and workingset_refault_anon of memory.stat).
	RefaultPages uint64
	// LimitHits counts how often the cgroup itself hit memory.max or memory.high (memory.events.local).
	LimitHits uint64
}

// ParseLimit parses memory.max or memory.high. The second result is false for "max" and for anything
// that is not a positive number.
func ParseLimit(s string) (uint64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "max" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

// ParsePressureFull returns the total= value of the "full" line of memory.pressure.
func ParsePressureFull(s string) (uint64, bool) {
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "full" {
			continue
		}
		for _, f := range fields[1:] {
			if v, ok := strings.CutPrefix(f, "total="); ok {
				n, err := strconv.ParseUint(v, 10, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}

// ParseRefaultPages sums workingset_refault_file and workingset_refault_anon of memory.stat. Missing keys
// count as zero: the anon counter does not exist without swap, and both are absent before kernel 5.9.
func ParseRefaultPages(s string) uint64 {
	var sum uint64
	for _, line := range strings.Split(s, "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok || (key != "workingset_refault_file" && key != "workingset_refault_anon") {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
			sum += n
		}
	}
	return sum
}

// ParseLimitHits sums the max and high counters of memory.events.local.
func ParseLimitHits(s string) uint64 {
	var sum uint64
	for _, line := range strings.Split(s, "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok || (key != "max" && key != "high") {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
			sum += n
		}
	}
	return sum
}
