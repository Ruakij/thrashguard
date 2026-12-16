// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && e2e

// Package e2e runs the real binary against real cgroups: a process that reads a file larger than its memory.max
// must be killed, one whose file fits must not. make e2e runs it as root in a privileged container.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const cgroupRoot = "/sys/fs/cgroup"

const (
	helperEnv = "THRASHGUARD_E2E_READER"
	mib       = 1 << 20
)

// TestMain turns the test binary into the process that is put in the cgroups: with helperEnv set it reads the
// named file forever instead of running tests. A copy of the test binary needs no other program in the container.
func TestMain(m *testing.M) {
	if path := os.Getenv(helperEnv); path != "" {
		size, _ := strconv.Atoi(os.Getenv(helperEnv + "_MIB"))
		reader(path, size*mib)
		return
	}
	os.Exit(m.Run())
}

// reader creates the file inside the cgroup, so that its page cache is charged to it, then reads it round and
// round. A file larger than memory.max can never stay cached: every pass evicts what the next pass needs. Each chunk
// is synced, because dirty pages cannot be reclaimed: on a slow disk the cgroup would hit the real OOM killer
// while writing instead of thrashing while reading.
func reader(path string, size int) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	chunk := make([]byte, mib)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	for written := 0; written < size; written += len(chunk) {
		if _, err := f.Write(chunk); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if err := f.Sync(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	for {
		for off := int64(0); off < int64(size); off += int64(len(chunk)) {
			if _, err := f.ReadAt(chunk, off); err != nil && err != io.EOF {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// parent creates the cgroup the guard watches, with the memory controller enabled for its children.
func parent(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		t.Skip("not a cgroup v2 host:", err)
	}
	dir := filepath.Join(cgroupRoot, fmt.Sprintf("thrashguard-e2e-%d", os.Getpid()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Skip("cannot create a cgroup, not root or not delegated:", err)
	}
	t.Cleanup(func() { removeAll(t, dir) })
	// Both writes fail harmlessly when the controller is already enabled or cannot be.
	_ = os.WriteFile(filepath.Join(cgroupRoot, "cgroup.subtree_control"), []byte("+memory"), 0o644)
	if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("+memory"), 0o644); err != nil {
		t.Skip("the memory controller is not available:", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "memory.pressure")); err != nil {
		t.Skip("no memory.pressure, which needs Linux 4.20 and PSI:", err)
	}
	return dir
}

func removeAll(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			removeAll(t, filepath.Join(dir, e.Name()))
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0o644)
	for i := 0; i < 100; i++ {
		if err := os.Remove(dir); err == nil || os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type reading struct {
	cmd  *exec.Cmd
	dir  string
	exit chan error
}

// start runs a reader of a file of fileMiB inside a new child cgroup with the given memory.max.
func start(t *testing.T, parentDir, name string, limitMiB, fileMiB int) *reading {
	t.Helper()
	dir := filepath.Join(parentDir, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(strconv.Itoa(limitMiB*mib)), 0o644); err != nil {
		t.Skip("memory.max cannot be set:", err)
	}
	// Without swap the only way to free memory is to drop file pages, which is the thrash under test.
	_ = os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("0"), 0o644)

	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), helperEnv+"="+filepath.Join(t.TempDir(), name+".dat"), fmt.Sprintf("%s_MIB=%d", helperEnv, fileMiB))
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(d.Fd())}
	if err := cmd.Start(); err != nil {
		t.Skip("cannot start a process in a cgroup, which needs Linux 5.7:", err)
	}
	r := &reading{cmd: cmd, dir: dir, exit: make(chan error, 1)}
	go func() { r.exit <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return r
}

func (r *reading) diagnostics() string {
	var b strings.Builder
	for _, f := range []string{"memory.current", "memory.max", "memory.pressure", "memory.events.local"} {
		data, _ := os.ReadFile(filepath.Join(r.dir, f))
		fmt.Fprintf(&b, "%s: %s", f, strings.ReplaceAll(string(data), "\n", " | "))
		b.WriteString("\n")
	}
	stat, _ := os.ReadFile(filepath.Join(r.dir, "memory.stat"))
	for _, l := range strings.Split(string(stat), "\n") {
		if strings.HasPrefix(l, "workingset_") || strings.HasPrefix(l, "file ") || strings.HasPrefix(l, "anon ") {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}

func build(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "thrashguard")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/thrashguard")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func TestThrashingCgroupIsKilledAndAHealthyOneSurvives(t *testing.T) {
	dir := parent(t)
	bin := build(t)

	// 150 MiB of file in a 40 MiB cgroup thrashes. 8 MiB in the same limit fits and stays cached.
	thrasher := start(t, dir, "thrasher.scope", 40, 150)
	healthy := start(t, dir, "healthy.scope", 40, 8)

	var log syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	// The stall threshold is low because a fast disk (CI runners, NVMe) serves the rereads with a stall of only about
	// 0.4%; the rereads and limit hits still separate the thrasher from the control, which has none.
	guard := exec.CommandContext(ctx, bin, "-cgroup-root", dir, "-interval", "1s", "-window", "20s", "-stall", "0.05", "-kill", "-log-level", "debug")
	guard.Stderr, guard.Stdout = &log, &log
	if err := guard.Start(); err != nil {
		t.Fatal(err)
	}
	guardDone := make(chan struct{})
	go func() { _ = guard.Wait(); close(guardDone) }()
	t.Cleanup(func() { cancel(); <-guardDone })

	select {
	case err := <-thrasher.exit:
		ws, ok := exitStatus(err)
		if !ok || ws.Signal() != syscall.SIGKILL {
			t.Fatalf("the thrasher ended, but not by SIGKILL: %v\nguard log:\n%s", err, log.String())
		}
	case <-time.After(3 * time.Minute):
		t.Fatalf("the thrasher was not killed within 3 minutes\n%s\nguard log:\n%s", thrasher.diagnostics(), log.String())
	case <-guardDone:
		t.Fatalf("the guard exited\n%s", log.String())
	}

	if !strings.Contains(log.String(), "thrashing, killed") || !strings.Contains(log.String(), "thrasher.scope") {
		t.Errorf("the kill is not logged:\n%s", log.String())
	}

	select {
	case err := <-healthy.exit:
		t.Fatalf("the healthy control ended: %v\n%s\nguard log:\n%s", err, healthy.diagnostics(), log.String())
	default:
	}
	for _, l := range strings.Split(log.String(), "\n") {
		if strings.Contains(l, "killed") {
			t.Log(l)
			if strings.Contains(l, "healthy.scope") {
				t.Errorf("the guard killed the control: %s", l)
			}
		}
	}
	t.Logf("healthy control at the end:\n%s", healthy.diagnostics())
}

func exitStatus(err error) (syscall.WaitStatus, bool) {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return 0, false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ws, ok
}
