// SPDX-License-Identifier: GPL-3.0-or-later

package cgroup

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Node is one cgroup directory.
type Node struct {
	// Rel is the path below the cgroup root, "/" for the root itself.
	Rel string
	// Dir is the directory on disk.
	Dir string
	// ID identifies the cgroup, see FileID.
	ID       uint64
	Children []*Node
}

// Leaf reports whether the cgroup has no child cgroups.
func (n *Node) Leaf() bool { return len(n.Children) == 0 }

// Walk calls fn for the node and all its descendants, parents first.
func (n *Node) Walk(fn func(*Node)) {
	fn(n)
	for _, c := range n.Children {
		c.Walk(fn)
	}
}

// Scanner lists the cgroup tree below Root.
type Scanner struct {
	Root string
	// ID overrides FileID, for tests.
	ID func(path string, fi fs.FileInfo) uint64
}

func (s *Scanner) id(p string, fi fs.FileInfo) uint64 {
	if s.ID != nil {
		return s.ID(p, fi)
	}
	return FileID(p, fi)
}

// Tree reads the directory tree. A directory that vanishes between listing and stat is left out, one that
// vanishes while its own entries are read stays as a leaf. Reading its files then fails, which the guard skips.
func (s *Scanner) Tree() (*Node, error) {
	fi, err := os.Stat(s.Root)
	if err != nil {
		return nil, err
	}
	root := &Node{Rel: "/", Dir: s.Root, ID: s.id(s.Root, fi)}
	s.fill(root)
	return root, nil
}

func (s *Scanner) fill(n *Node) {
	entries, err := os.ReadDir(n.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		dir := filepath.Join(n.Dir, e.Name())
		child := &Node{Rel: path.Join(n.Rel, e.Name()), Dir: dir, ID: s.id(dir, fi)}
		n.Children = append(n.Children, child)
		s.fill(child)
	}
}

func pathID(p string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(p))
	return h.Sum64()
}

func read(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	return string(b), err
}

// MemoryLimit returns the smaller of memory.max and memory.high of the cgroup. The second result is false
// when neither is set, or when the cgroup has no memory controller.
func MemoryLimit(dir string) (uint64, bool) {
	var limit uint64
	var found bool
	for _, name := range []string{"memory.max", "memory.high"} {
		s, err := read(dir, name)
		if err != nil {
			continue
		}
		if n, ok := ParseLimit(s); ok && (!found || n < limit) {
			limit, found = n, true
		}
	}
	return limit, found
}

// ReadCounters reads all counters of a cgroup. A missing memory.stat key is zero, a missing memory.pressure
// or memory.events.local file is an error as the cgroup cannot be judged without them.
func ReadCounters(dir string) (Counters, error) {
	var c Counters
	s, err := read(dir, "memory.pressure")
	if err != nil {
		return c, err
	}
	stall, ok := ParsePressureFull(s)
	if !ok {
		return c, fmt.Errorf("%s: no full line in memory.pressure", dir)
	}
	c.StallUs = stall
	if s, err = read(dir, "memory.events.local"); err != nil {
		return c, err
	}
	c.LimitHits = ParseLimitHits(s)
	c.RefaultPages, err = ReadRefaultPages(dir)
	return c, err
}

// ReadRefaultPages reads only the refault counters of memory.stat.
func ReadRefaultPages(dir string) (uint64, error) {
	s, err := read(dir, "memory.stat")
	if err != nil {
		return 0, err
	}
	return ParseRefaultPages(s), nil
}

// HasProcs reports whether cgroup.procs lists at least one process.
func HasProcs(dir string) bool {
	f, err := os.Open(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return false
	}
	defer f.Close()
	var b [1]byte
	n, _ := f.Read(b[:])
	return n > 0
}

// HasPID reports whether cgroup.procs lists the process. The kernel lists the processes by their ID in the PID
// namespace of the reader, so this finds the own cgroup also from a container.
func HasPID(dir string, pid int) bool {
	s, err := read(dir, "cgroup.procs")
	return err == nil && slices.Contains(strings.Fields(s), strconv.Itoa(pid))
}

// ErrGone is returned by Kill when the cgroup does not exist any more.
var ErrGone = errors.New("cgroup is gone")

// ErrReplaced is returned by Kill when the path now belongs to another cgroup than the one that was judged.
var ErrReplaced = errors.New("cgroup was replaced")

// gone reports the errors of a cgroup that was removed: ENOENT for its files, ENODEV for an open file of it.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENODEV)
}

// Kill writes 1 to cgroup.kill, which sends SIGKILL to every process of the cgroup and its descendants.
// The directory is opened first and must have the ID the cgroup was judged under, so that a path that
// systemd reused for a new cgroup is never killed. cgroup.kill is then opened relative to that directory.
// id is FileID when nil.
func Kill(dir string, want uint64, id func(path string, fi fs.FileInfo) uint64) error {
	if id == nil {
		id = FileID
	}
	d, err := os.Open(dir)
	if err != nil {
		if gone(err) {
			return ErrGone
		}
		return err
	}
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		if gone(err) {
			return ErrGone
		}
		return err
	}
	if got := id(dir, fi); got != want {
		return fmt.Errorf("%w: %s has ID %d, judged as %d", ErrReplaced, dir, got, want)
	}
	f, err := openKill(d)
	if err != nil {
		if gone(err) {
			if _, serr := os.Stat(dir); serr != nil {
				return ErrGone
			}
			return fmt.Errorf("%s has no cgroup.kill, which needs Linux 5.14 or newer: %w", dir, err)
		}
		return err
	}
	defer f.Close()
	if _, err := io.WriteString(f, "1"); err != nil {
		if gone(err) {
			return ErrGone
		}
		return err
	}
	return nil
}

// CheckPressure fails unless the root cgroup has a readable memory.pressure, which is missing when PSI is
// disabled (psi=0 on the kernel command line or CONFIG_PSI off).
func CheckPressure(root string) error {
	if _, err := read(root, "memory.pressure"); err != nil {
		return fmt.Errorf("%s/memory.pressure is not readable, PSI must be enabled in the kernel: %w", root, err)
	}
	return nil
}
