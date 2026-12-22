// SPDX-License-Identifier: GPL-3.0-or-later

package cgroup

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func rels(n *Node) []string {
	var out []string
	n.Walk(func(n *Node) { out = append(out, n.Rel) })
	return out
}

func TestMemoryLimitTakesTheSmallerOne(t *testing.T) {
	tests := []struct {
		name      string
		max, high string
		want      uint64
		wantLimit bool
		skipMax   bool
		skipHigh  bool
	}{
		{name: "both unlimited", max: "max\n", high: "max\n"},
		{name: "high only", max: "max\n", high: "1000\n", want: 1000, wantLimit: true},
		{name: "max only", max: "1000\n", high: "max\n", want: 1000, wantLimit: true},
		{name: "max below high", max: "500\n", high: "1000\n", want: 500, wantLimit: true},
		{name: "high below max", max: "1000\n", high: "500\n", want: 500, wantLimit: true},
		{name: "no memory.high file", max: "700\n", skipHigh: true, want: 700, wantLimit: true},
		{name: "no memory.max file", high: "700\n", skipMax: true, want: 700, wantLimit: true},
		{name: "no memory controller", skipMax: true, skipHigh: true},
		{name: "garbage is no limit", max: "lots\n", high: "0\n"},
		{name: "garbage next to a limit", max: "lots\n", high: "900\n", want: 900, wantLimit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := t.TempDir()
			if !tt.skipMax {
				write(t, d, "memory.max", tt.max)
			}
			if !tt.skipHigh {
				write(t, d, "memory.high", tt.high)
			}
			if n, ok := MemoryLimit(d); n != tt.want || ok != tt.wantLimit {
				t.Fatalf("got %d %v, want %d %v", n, ok, tt.want, tt.wantLimit)
			}
		})
	}
	if _, ok := MemoryLimit(filepath.Join(t.TempDir(), "gone")); ok {
		t.Fatal("a missing cgroup reported a limit")
	}
}

func TestTree(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "b"), "cgroup.procs", "")
	write(t, filepath.Join(root, "c"), "cgroup.procs", "")
	// Files and symlinks are no cgroups.
	write(t, root, "cgroup.controllers", "memory\n")
	if err := os.Symlink(filepath.Join(root, "c"), filepath.Join(root, "link")); err != nil {
		t.Skip("no symlinks:", err)
	}
	tree, err := (&Scanner{Root: root}).Tree()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/", "/a", "/a/b", "/c"}
	if got := rels(tree); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if tree.Children[0].Leaf() || !tree.Children[1].Leaf() || tree.Leaf() {
		t.Fatal("leaf detection is wrong")
	}
	if tree.Children[0].ID == tree.Children[1].ID {
		t.Fatal("directories share an ID")
	}
	if got := tree.Children[0].Children[0]; got.Dir != filepath.Join(root, "a", "b") || got.Rel != "/a/b" {
		t.Fatalf("nested node: %+v", got)
	}
}

func TestTreeOfAMissingRoot(t *testing.T) {
	if _, err := (&Scanner{Root: filepath.Join(t.TempDir(), "gone")}).Tree(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want a not-exist error", err)
	}
}

func TestTreeOfAnEmptyRoot(t *testing.T) {
	tree, err := (&Scanner{Root: t.TempDir()}).Tree()
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Leaf() || tree.Rel != "/" {
		t.Fatalf("got %+v", tree)
	}
}

// A cgroup that is removed after its parent was listed is left out, and one removed while it is being read
// stays as a leaf instead of failing the walk.
func TestTreeWithCgroupsRemovedWhileWalking(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"a", "b/child", "c"} {
		write(t, filepath.Join(root, d), "cgroup.procs", "")
	}
	s := &Scanner{Root: root}
	s.ID = func(p string, fi fs.FileInfo) uint64 {
		switch p {
		case filepath.Join(root, "a"):
			// The parent was listed already, so "b" is a known entry that no longer exists.
			if err := os.RemoveAll(filepath.Join(root, "b")); err != nil {
				t.Fatal(err)
			}
		case filepath.Join(root, "c"):
			// Gone before its own entries are read.
			if err := os.RemoveAll(filepath.Join(root, "c")); err != nil {
				t.Fatal(err)
			}
		}
		return FileID(p, fi)
	}
	tree, err := s.Tree()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rels(tree), []string{"/", "/a", "/c"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestTreeUsesTheIDOverride(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a"), "cgroup.procs", "")
	var seen []string
	s := &Scanner{Root: root, ID: func(p string, _ fs.FileInfo) uint64 {
		seen = append(seen, p)
		return 7
	}}
	tree, err := s.Tree()
	if err != nil {
		t.Fatal(err)
	}
	if tree.ID != 7 || tree.Children[0].ID != 7 || len(seen) != 2 {
		t.Fatalf("got %+v, saw %v", tree, seen)
	}
}

type noInode struct{ fs.FileInfo }

func (noInode) Sys() any { return nil }

func TestFileID(t *testing.T) {
	d := t.TempDir()
	e := filepath.Join(d, "e")
	if err := os.Mkdir(e, 0o755); err != nil {
		t.Fatal(err)
	}
	fd, _ := os.Stat(d)
	fe, _ := os.Stat(e)
	idD := FileID(d, fd)
	if idD == FileID(e, fe) || idD != FileID(d, fd) {
		t.Fatal("the inode must be stable and differ between directories")
	}
	// Without an inode the path is the identity.
	if FileID(d, noInode{fd}) != pathID(d) || pathID(d) == pathID(e) {
		t.Fatal("the path fallback must be the hash of the path")
	}
}

func TestFileIDChangesWhenThePathIsReused(t *testing.T) {
	d := filepath.Join(t.TempDir(), "unit.service")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(d)
	old := FileID(d, fi)
	// The old directory stays alive under another name, so its inode cannot be reused.
	if err := os.Rename(d, d+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	fi, _ = os.Stat(d)
	if FileID(d, fi) == old {
		t.Fatal("a new directory at a reused path kept the ID")
	}
}

func TestHasProcs(t *testing.T) {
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
	if HasProcs(filepath.Join(d, "gone")) {
		t.Fatal("a missing cgroup has no processes")
	}
}

func TestKill(t *testing.T) {
	d := t.TempDir()
	fi, _ := os.Stat(d)
	id := FileID(d, fi)
	if err := Kill(d, id, nil); err == nil || errors.Is(err, ErrGone) || !strings.Contains(err.Error(), "5.14") {
		t.Fatalf("a cgroup without cgroup.kill is an error that names the kernel, not gone: %v", err)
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
}

func TestKillUsesTheIDOverride(t *testing.T) {
	d := t.TempDir()
	write(t, d, "cgroup.kill", "")
	var seen string
	id := func(p string, _ fs.FileInfo) uint64 { seen = p; return 5 }
	if err := Kill(d, 5, id); err != nil || seen != d {
		t.Fatalf("got %v, asked for the ID of %q", err, seen)
	}
	if err := Kill(d, 6, id); !errors.Is(err, ErrReplaced) {
		t.Fatalf("got %v, want ErrReplaced", err)
	}
}

func TestKillOfAGoneCgroup(t *testing.T) {
	if err := Kill(filepath.Join(t.TempDir(), "gone"), 1, nil); !errors.Is(err, ErrGone) {
		t.Fatalf("got %v, want ErrGone", err)
	}
}

// The path of a cgroup that was removed and created again belongs to another cgroup. The old one still
// exists here, so the inode is not reused and the ID differs on any filesystem.
func TestKillRefusesAReusedPath(t *testing.T) {
	d := filepath.Join(t.TempDir(), "unit.service")
	write(t, d, "cgroup.kill", "")
	fi, _ := os.Stat(d)
	old := FileID(d, fi)
	if err := os.Rename(d, d+".old"); err != nil {
		t.Fatal(err)
	}
	write(t, d, "cgroup.kill", "")
	if err := Kill(d, old, nil); !errors.Is(err, ErrReplaced) {
		t.Fatalf("got %v, want ErrReplaced", err)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "cgroup.kill")); len(b) != 0 {
		t.Fatalf("the new cgroup was killed: %q", b)
	}
}

func TestKillOfAFile(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Kill(f, 1, func(string, fs.FileInfo) uint64 { return 1 }); err == nil || errors.Is(err, ErrGone) {
		t.Fatalf("a file is no cgroup: %v", err)
	}
}

func TestGone(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"enoent", &os.PathError{Op: "open", Err: syscall.ENOENT}, true},
		{"enodev", &os.PathError{Op: "write", Err: syscall.ENODEV}, true},
		{"not exist", fs.ErrNotExist, true},
		{"wrapped enodev", errors.Join(errors.New("x"), syscall.ENODEV), true},
		{"permission", &os.PathError{Op: "open", Err: syscall.EACCES}, false},
		{"busy", syscall.EBUSY, false},
		{"nil", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := gone(tt.err); got != tt.want {
				t.Fatalf("gone(%v) = %v", tt.err, got)
			}
		})
	}
}

func TestReadCounters(t *testing.T) {
	const pressure = "some avg10=0 avg60=0 avg300=0 total=9000\nfull avg10=0 avg60=0 avg300=0 total=5000\n"
	tests := []struct {
		name    string
		files   map[string]string
		want    Counters
		wantErr string
	}{
		{
			name:  "all files",
			files: map[string]string{"memory.pressure": pressure, "memory.events.local": "high 1\nmax 2\n", "memory.stat": "anon 1\nworkingset_refault_file 40\nworkingset_refault_anon 2\n"},
			want:  Counters{StallUs: 5000, LimitHits: 3, RefaultPages: 42},
		},
		{
			name:  "memory.stat without refault keys",
			files: map[string]string{"memory.pressure": pressure, "memory.events.local": "max 1\n", "memory.stat": "anon 1\n"},
			want:  Counters{StallUs: 5000, LimitHits: 1},
		},
		{
			name:  "restore counters are not the signal",
			files: map[string]string{"memory.pressure": pressure, "memory.events.local": "max 1\n", "memory.stat": "workingset_restore_file 99\n"},
			want:  Counters{StallUs: 5000, LimitHits: 1},
		},
		{name: "no files", wantErr: "memory.pressure"},
		{name: "pressure without a full line", files: map[string]string{"memory.pressure": "some total=1\n"}, wantErr: "no full line"},
		{name: "pressure with a broken total", files: map[string]string{"memory.pressure": "full total=x\n"}, wantErr: "no full line"},
		{name: "no events file", files: map[string]string{"memory.pressure": pressure, "memory.stat": ""}, wantErr: "memory.events.local"},
		{name: "no stat file", files: map[string]string{"memory.pressure": pressure, "memory.events.local": ""}, wantErr: "memory.stat"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := t.TempDir()
			for name, content := range tt.files {
				write(t, d, name, content)
			}
			c, err := ReadCounters(d)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %v, want an error with %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || c != tt.want {
				t.Fatalf("got %+v %v, want %+v", c, err, tt.want)
			}
		})
	}
}

func TestReadRefaultPages(t *testing.T) {
	d := t.TempDir()
	if _, err := ReadRefaultPages(d); err == nil {
		t.Fatal("a missing memory.stat is an error")
	}
	write(t, d, "memory.stat", "workingset_refault_file 3\nworkingset_refault_anon 4\n")
	if n, err := ReadRefaultPages(d); err != nil || n != 7 {
		t.Fatalf("got %d %v", n, err)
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

func TestCheckV2RefusesOtherFilesystems(t *testing.T) {
	if err := CheckV2(t.TempDir()); err == nil {
		t.Fatal("a temporary directory is no cgroup2 mount")
	}
	if err := CheckV2(filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Fatal("a missing path is no cgroup2 mount")
	}
}

func TestHasPID(t *testing.T) {
	d := t.TempDir()
	if HasPID(d, 7) {
		t.Fatal("found in a cgroup without cgroup.procs")
	}
	write(t, d, "cgroup.procs", "0\n17\n7\n")
	if !HasPID(d, 7) || HasPID(d, 1) {
		t.Fatalf("HasPID(7) = %v, HasPID(1) = %v", HasPID(d, 7), HasPID(d, 1))
	}
}

// The real hierarchy lists the own process in exactly one cgroup.
func TestHasPIDFindsTheOwnCgroup(t *testing.T) {
	const root = "/sys/fs/cgroup"
	if err := CheckV2(root); err != nil {
		t.Skip(err)
	}
	tree, err := (&Scanner{Root: root}).Tree()
	if err != nil {
		t.Fatal(err)
	}
	var own []string
	tree.Walk(func(n *Node) {
		if HasPID(n.Dir, os.Getpid()) {
			own = append(own, n.Rel)
		}
	})
	if len(own) != 1 {
		t.Fatalf("the own process is listed in %q, want one cgroup", own)
	}
	t.Log("own cgroup:", own[0])
}
