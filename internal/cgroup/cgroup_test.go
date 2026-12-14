// SPDX-License-Identifier: GPL-3.0-or-later

package cgroup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLimit(t *testing.T) {
	for in, want := range map[string]struct {
		n  uint64
		ok bool
	}{
		"max\n":       {0, false},
		"":            {0, false},
		"52428800\n":  {52428800, true},
		"garbage":     {0, false},
		"0":           {0, false},
		" 1048576 \n": {1048576, true},
	} {
		if n, ok := ParseLimit(in); n != want.n || ok != want.ok {
			t.Errorf("ParseLimit(%q) = %d %v, want %d %v", in, n, ok, want.n, want.ok)
		}
	}
}

func TestParsePressureFull(t *testing.T) {
	in := "some avg10=1.00 avg60=2.00 avg300=3.00 total=111\nfull avg10=0.50 avg60=0.40 avg300=0.30 total=987654\n"
	if n, ok := ParsePressureFull(in); !ok || n != 987654 {
		t.Fatalf("got %d %v", n, ok)
	}
	if _, ok := ParsePressureFull("some avg10=0 total=1\n"); ok {
		t.Fatal("a file without a full line must not parse")
	}
}

func TestParseRestorePagesToleratesMissingKeys(t *testing.T) {
	if n := ParseRestorePages("anon 1\nworkingset_restore_file 40\nworkingset_restore_anon 2\n"); n != 42 {
		t.Fatalf("got %d, want 42", n)
	}
	if n := ParseRestorePages("anon 1\nworkingset_restore_file 40\n"); n != 40 {
		t.Fatalf("without anon: got %d, want 40", n)
	}
	if n := ParseRestorePages("anon 1\n"); n != 0 {
		t.Fatalf("without any key: got %d, want 0", n)
	}
}

func TestParseLimitHits(t *testing.T) {
	if n := ParseLimitHits("low 0\nhigh 3\nmax 4\noom 0\noom_kill 0\n"); n != 7 {
		t.Fatalf("got %d, want 7", n)
	}
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryLimitTakesTheSmallerOne(t *testing.T) {
	d := t.TempDir()
	write(t, d, "memory.max", "max\n")
	write(t, d, "memory.high", "1000\n")
	if n, ok := MemoryLimit(d); !ok || n != 1000 {
		t.Fatalf("high only: %d %v", n, ok)
	}
	write(t, d, "memory.max", "500\n")
	if n, ok := MemoryLimit(d); !ok || n != 500 {
		t.Fatalf("both: %d %v", n, ok)
	}
	write(t, d, "memory.max", "max\n")
	write(t, d, "memory.high", "max\n")
	if _, ok := MemoryLimit(d); ok {
		t.Fatal("unlimited cgroup reported a limit")
	}
	if _, ok := MemoryLimit(t.TempDir()); ok {
		t.Fatal("cgroup without files reported a limit")
	}
}

func TestTree(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "b"), "cgroup.procs", "")
	write(t, filepath.Join(root, "c"), "cgroup.procs", "")
	tree, err := (&Scanner{Root: root}).Tree()
	if err != nil {
		t.Fatal(err)
	}
	var rels []string
	tree.Walk(func(n *Node) { rels = append(rels, n.Rel) })
	want := []string{"/", "/a", "/a/b", "/c"}
	if len(rels) != len(want) {
		t.Fatalf("got %v, want %v", rels, want)
	}
	for i := range want {
		if rels[i] != want[i] {
			t.Fatalf("got %v, want %v", rels, want)
		}
	}
	if tree.Children[0].Leaf() || !tree.Children[1].Leaf() {
		t.Fatal("leaf detection is wrong")
	}
	if tree.Children[0].ID == tree.Children[1].ID {
		t.Fatal("directories share an ID")
	}
}

func TestHasProcsAndKill(t *testing.T) {
	d := t.TempDir()
	if HasProcs(d) {
		t.Fatal("no cgroup.procs file")
	}
	write(t, d, "cgroup.procs", "")
	if HasProcs(d) {
		t.Fatal("empty cgroup.procs")
	}
	write(t, d, "cgroup.procs", "123\n")
	if !HasProcs(d) {
		t.Fatal("non-empty cgroup.procs")
	}

	fi, _ := os.Stat(d)
	id := FileID(d, fi)
	if err := Kill(d, id, nil); err == nil || errors.Is(err, ErrGone) {
		t.Fatalf("a cgroup without cgroup.kill is an error, not gone: %v", err)
	}
	write(t, d, "cgroup.kill", "")
	if err := Kill(d, id+1, nil); !errors.Is(err, ErrReplaced) {
		t.Fatalf("a directory with another ID must not be killed: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "cgroup.kill")); len(b) != 0 {
		t.Fatalf("cgroup.kill written for a replaced cgroup: %q", b)
	}
	if err := Kill(d, id, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "cgroup.kill")); string(b) != "1" {
		t.Fatalf("cgroup.kill = %q", b)
	}
	if err := Kill(filepath.Join(d, "gone"), 1, nil); !errors.Is(err, ErrGone) {
		t.Fatalf("got %v, want ErrGone", err)
	}
}

func TestReadCounters(t *testing.T) {
	d := t.TempDir()
	if _, err := ReadCounters(d); err == nil {
		t.Fatal("expected an error without memory.pressure")
	}
	write(t, d, "memory.pressure", "full avg10=0 avg60=0 avg300=0 total=5000\n")
	write(t, d, "memory.events.local", "high 1\nmax 2\n")
	write(t, d, "memory.stat", "anon 1\n")
	c, err := ReadCounters(d)
	if err != nil {
		t.Fatal(err)
	}
	if c.StallUs != 5000 || c.LimitHits != 3 || c.RestorePages != 0 {
		t.Fatalf("got %+v", c)
	}
}

func TestCheckPressure(t *testing.T) {
	d := t.TempDir()
	if err := CheckPressure(d); err == nil || !strings.Contains(err.Error(), "PSI") {
		t.Fatalf("a root without memory.pressure must fail with a hint at PSI: %v", err)
	}
	write(t, d, "memory.pressure", "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	if err := CheckPressure(d); err != nil {
		t.Fatal(err)
	}
}
