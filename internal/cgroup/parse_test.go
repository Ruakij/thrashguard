// SPDX-License-Identifier: GPL-3.0-or-later

package cgroup

import (
	"math"
	"strconv"
	"testing"
)

func TestParseLimit(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want uint64
		ok   bool
	}{
		{"max", "max\n", 0, false},
		{"empty", "", 0, false},
		{"only a newline", "\n", 0, false},
		{"a limit", "52428800\n", 52428800, true},
		{"without newline", "52428800", 52428800, true},
		{"surrounding blanks", " 1048576 \n", 1048576, true},
		{"garbage", "garbage", 0, false},
		{"zero", "0", 0, false},
		{"negative", "-1", 0, false},
		{"float", "1.5", 0, false},
		{"exponent", "1e3", 0, false},
		{"hex", "0x10", 0, false},
		{"trailing words", "52428800 bytes", 0, false},
		{"the largest value", strconv.FormatUint(math.MaxUint64, 10), math.MaxUint64, true},
		{"one more than the largest", "18446744073709551616", 0, false},
		{"huge", "99999999999999999999999999999999", 0, false},
		{"capitalised max", "MAX", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if n, ok := ParseLimit(tt.in); n != tt.want || ok != tt.ok {
				t.Errorf("ParseLimit(%q) = %d %v, want %d %v", tt.in, n, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestParsePressureFull(t *testing.T) {
	const some = "some avg10=1.00 avg60=2.00 avg300=3.00 total=111\n"
	tests := []struct {
		name string
		in   string
		want uint64
		ok   bool
	}{
		{"both lines", some + "full avg10=0.50 avg60=0.40 avg300=0.30 total=987654\n", 987654, true},
		{"full first", "full avg10=0 avg60=0 avg300=0 total=7\n" + some, 7, true},
		{"only some", some, 0, false},
		{"empty", "", 0, false},
		{"full without total", some + "full avg10=0 avg60=0 avg300=0\n", 0, false},
		{"total not a number", some + "full avg10=0 total=abc\n", 0, false},
		{"total negative", some + "full avg10=0 total=-4\n", 0, false},
		{"total empty", some + "full total=\n", 0, false},
		{"total overflows", some + "full total=18446744073709551616\n", 0, false},
		{"total at the limit", some + "full total=18446744073709551615\n", math.MaxUint64, true},
		{"first full line wins", "full total=1\nfull total=2\n", 1, true},
		{"no newline at the end", "full avg10=0 total=9", 9, true},
		{"crlf", "full avg10=0 total=9\r\n", 9, true},
		{"a key that only starts with full", "fullish total=5\n", 0, false},
		{"total in another field", "full avg10=total=5\n", 0, false},
		{"blank lines around", "\n\n  full  avg10=0   total=3 \n\n", 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if n, ok := ParsePressureFull(tt.in); n != tt.want || ok != tt.ok {
				t.Errorf("ParsePressureFull(%q) = %d %v, want %d %v", tt.in, n, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestParseRefaultPages(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want uint64
	}{
		{"file and anon", "anon 1\nworkingset_refault_file 40\nworkingset_refault_anon 2\n", 42},
		{"file only, as without swap", "anon 1\nworkingset_refault_file 40\n", 40},
		{"anon only", "workingset_refault_anon 6\n", 6},
		{"no key, as before kernel 5.9", "anon 1\nfile 2\n", 0},
		{"empty", "", 0},
		// workingset_restore_* counts only pages that were active before the eviction. It is not the signal.
		{"restore counters only", "workingset_restore_file 900\nworkingset_restore_anon 900\n", 0},
		{"refault next to restore", "workingset_refault_file 5\nworkingset_restore_file 900\nworkingset_activate_file 70\n", 5},
		{"key that only starts like a counter", "workingset_refault_file_extra 9\nworkingset_refault_filex 9\n", 0},
		{"not a number", "workingset_refault_file lots\nworkingset_refault_anon 3\n", 3},
		{"negative", "workingset_refault_file -3\n", 0},
		{"no value", "workingset_refault_file\nworkingset_refault_anon 4\n", 4},
		{"no newline at the end", "workingset_refault_file 8", 8},
		{"blanks around the value", "workingset_refault_file  8 \n", 8},
		{"the sum saturates", "workingset_refault_file 18446744073709551615\nworkingset_refault_anon 5\n", math.MaxUint64},
		{"huge on its own", "workingset_refault_file 18446744073709551615\n", math.MaxUint64},
		{"overflowing value", "workingset_refault_file 18446744073709551616\n", 0},
		{"crlf", "workingset_refault_file 8\r\n", 8},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if n := ParseRefaultPages(tt.in); n != tt.want {
				t.Errorf("ParseRefaultPages(%q) = %d, want %d", tt.in, n, tt.want)
			}
		})
	}
}

func TestParseLimitHits(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want uint64
	}{
		{"max and high", "low 0\nhigh 1\nmax 2\noom 7\noom_kill 8\n", 3},
		{"max only", "max 5\n", 5},
		{"high only", "high 5\n", 5},
		{"neither", "low 3\noom 1\noom_kill 1\n", 0},
		{"empty", "", 0},
		{"keys that only start like the counters", "max_x 4\nhighest 4\n", 0},
		{"not a number", "max none\nhigh 2\n", 2},
		{"no newline at the end", "max 3", 3},
		{"the sum saturates", "max 18446744073709551615\nhigh 1\n", math.MaxUint64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if n := ParseLimitHits(tt.in); n != tt.want {
				t.Errorf("ParseLimitHits(%q) = %d, want %d", tt.in, n, tt.want)
			}
		})
	}
}
