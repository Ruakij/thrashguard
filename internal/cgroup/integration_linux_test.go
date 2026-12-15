// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && cgrouptest

package cgroup

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// root is the cgroup v2 mount. The tests skip when it is not one, when the kernel has no cgroup.kill or when
// the process may not create cgroups below it, so they run on a plain developer machine and in CI alike.
// make test-cgroup runs them as root in a privileged container.
const root = "/sys/fs/cgroup"

// sandbox creates a cgroup below the root that the test owns, and removes it with every process in it.
func sandbox(t *testing.T) string {
	t.Helper()
	if err := CheckV2(root); err != nil {
		t.Skip("not a cgroup v2 host:", err)
	}
	dir := filepath.Join(root, fmt.Sprintf("thrashguard-test-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Skip("cannot create a cgroup, not root or not delegated:", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0o644)
		for i := 0; i < 100; i++ {
			if err := os.Remove(dir); err == nil || errors.Is(err, os.ErrNotExist) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Errorf("cgroup %s could not be removed", dir)
	})
	if _, err := os.Stat(filepath.Join(dir, "cgroup.kill")); err != nil {
		t.Skip("no cgroup.kill, which needs Linux 5.14:", err)
	}
	return dir
}

// sleeper starts a process directly in the cgroup, so it needs neither cgroup.procs nor a move.
func sleeper(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(d.Fd())}
	if err := cmd.Start(); err != nil {
		t.Skip("cannot start a process in the cgroup:", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

func dirID(t *testing.T, dir string) uint64 {
	t.Helper()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return FileID(dir, fi)
}

// waitKilled waits for the process to end and reports the signal that ended it.
func waitKilled(t *testing.T, cmd *exec.Cmd) syscall.Signal {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the process survived cgroup.kill")
	}
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		t.Fatalf("the process did not die of a signal: %v", cmd.ProcessState)
	}
	return ws.Signal()
}

func TestRealCheckV2AndPressure(t *testing.T) {
	if err := CheckV2(root); err != nil {
		t.Skip("not a cgroup v2 host:", err)
	}
	if err := CheckPressure(root); err != nil {
		t.Skip("PSI is disabled:", err)
	}
	if _, ok := ParsePressureFull(mustRead(t, filepath.Join(root, "memory.pressure"))); !ok {
		t.Fatal("the real memory.pressure of the root has no full line")
	}
}

func TestRealKill(t *testing.T) {
	dir := sandbox(t)
	cmd := sleeper(t, dir)
	if !HasProcs(dir) {
		t.Fatal("the process is not in the cgroup")
	}
	if err := Kill(dir, dirID(t, dir), nil); err != nil {
		t.Fatal(err)
	}
	if sig := waitKilled(t, cmd); sig != syscall.SIGKILL {
		t.Fatalf("killed by %v, want SIGKILL", sig)
	}
	// Reading the cgroup after the kill must not break either.
	if HasProcs(dir) {
		t.Fatal("the cgroup still lists a process")
	}
}

func TestRealKillRefusesAnotherID(t *testing.T) {
	dir := sandbox(t)
	cmd := sleeper(t, dir)
	if err := Kill(dir, dirID(t, dir)+1, nil); !errors.Is(err, ErrReplaced) {
		t.Fatalf("got %v, want ErrReplaced", err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the process died although the ID did not match: %v", err)
	}
}

func TestRealKillOfARemovedCgroup(t *testing.T) {
	dir := sandbox(t)
	id := dirID(t, dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := Kill(dir, id, nil); !errors.Is(err, ErrGone) {
		t.Fatalf("got %v, want ErrGone", err)
	}
}

// A cgroup that is removed while a descriptor of its directory is open: opening cgroup.kill relative to it
// fails as gone, with ENOENT or ENODEV.
func TestRealKillRemovedUnderTheOpenDirectory(t *testing.T) {
	dir := sandbox(t)
	id := dirID(t, dir)
	hold, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := Kill(dir, id, nil); !errors.Is(err, ErrGone) {
		t.Fatalf("got %v, want ErrGone", err)
	}
	if _, err := openKill(hold); err == nil || !gone(err) {
		t.Fatalf("cgroup.kill of a removed cgroup must fail as gone (ENOENT or ENODEV): %v", err)
	}
}

func TestRealTreeAndCounters(t *testing.T) {
	dir := sandbox(t)
	tree, err := (&Scanner{Root: root}).Tree()
	if err != nil {
		t.Fatal(err)
	}
	var found *Node
	tree.Walk(func(n *Node) {
		if n.Dir == dir {
			found = n
		}
	})
	if found == nil || found.ID != dirID(t, dir) || !found.Leaf() {
		t.Fatalf("the new cgroup is not a leaf of the tree: %+v", found)
	}
	// The memory controller is enabled for the children of the root in most setups, and absent in some
	// containers. Without it there is nothing to read.
	if _, err := os.Stat(filepath.Join(dir, "memory.pressure")); err != nil {
		t.Skip("no memory controller below the root:", err)
	}
	c, err := ReadCounters(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c != (Counters{}) {
		t.Fatalf("a new cgroup has counters: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte("52428800"), 0o644); err != nil {
		t.Skip("memory.max is not writable:", err)
	}
	if n, ok := MemoryLimit(dir); !ok || n != 52428800 {
		t.Fatalf("got %d %v", n, ok)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}
