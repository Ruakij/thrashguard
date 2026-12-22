// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ruakij/thrashguard/internal/kube"
)

const (
	cid1 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	uid  = "6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	us   = "6f1b2c3d_4e5f_4a6b_8c7d_9e0f1a2b3c4d"
)

// syncBuffer is a log sink that the test can read while run still writes.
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

// testEnv is an env with nothing real in it: no cgroup check, no Kubernetes, no change of oom_score_adj.
func testEnv() (env, *syncBuffer, *syncBuffer) {
	out, errOut := &syncBuffer{}, &syncBuffer{}
	return env{
		getenv:      func(string) string { return "" },
		stdout:      out,
		stderr:      errOut,
		checkRoot:   func(string) error { return nil },
		inCluster:   func(string) (*kube.Client, error) { return nil, errors.New("not in a cluster") },
		protectSelf: func(*slog.Logger) {},
		pageSize:    4096,
	}, out, errOut
}

func TestVersion(t *testing.T) {
	e, out, _ := testEnv()
	old := version
	version = "1.2.3"
	defer func() { version = old }()
	if err := run(context.Background(), []string{"-version"}, e); err != nil {
		t.Fatal(err)
	}
	if out.String() != "1.2.3\n" {
		t.Fatalf("stdout = %q", out)
	}
}

func TestHelpListsEveryFlag(t *testing.T) {
	e, _, errOut := testEnv()
	if err := run(context.Background(), []string{"-h"}, e); err != nil {
		t.Fatalf("-h is no error: %v", err)
	}
	for _, f := range []string{"-cgroup-root", "-interval", "-window", "-stall", "-reread", "-kill", "-once", "-once-wait", "-kubernetes", "-log-level", "-version"} {
		if !strings.Contains(errOut.String(), f) {
			t.Errorf("the usage does not mention %s:\n%s", f, errOut)
		}
	}
	if !strings.Contains(errOut.String(), "refaulted") {
		t.Errorf("the help of -reread must name refaults:\n%s", errOut)
	}
}

func TestFlagAndValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"unknown flag", []string{"-nope"}, "flag provided but not defined"},
		{"bad exclusion", []string{"-exclude", "a/b", "-exclude=sshd.service"}, `invalid value "sshd.service" for flag -exclude`},
		{"boolean value after a space", []string{"-kill", "false"}, `unexpected argument "false"`},
		{"flags behind a stray argument", []string{"-kill", "false", "-window", "10m"}, `unexpected argument "false"`},
		{"stray argument first", []string{"dryrun", "-kill=false"}, `unexpected argument "dryrun"`},
		{"not a duration", []string{"-interval", "soon"}, "invalid value"},
		{"not a number", []string{"-stall", "many"}, "invalid value"},
		{"bad log level", []string{"-log-level", "loud"}, "-log-level"},
		{"zero interval", []string{"-interval", "0s"}, "-interval must be positive"},
		{"negative interval", []string{"-interval", "-5s"}, "-interval must be positive"},
		{"window below two intervals", []string{"-interval", "10s", "-window", "19s"}, "-window must be at least two intervals"},
		{"zero stall", []string{"-stall", "0"}, "-stall must be in"},
		{"stall above 100", []string{"-stall", "100.5"}, "-stall must be in"},
		{"negative reread", []string{"-reread", "-1"}, "-reread must be positive"},
		{"zero reread", []string{"-reread", "0"}, "-reread must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _, _ := testEnv()
			e.checkRoot = func(string) error { t.Error("the root was checked before the flags were valid"); return nil }
			// Canceled, so arguments that are accepted by mistake end the run instead of hanging the test.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := run(ctx, tt.args, e)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want an error with %q", err, tt.wantErr)
			}
		})
	}
}

func TestEdgeValuesAreAccepted(t *testing.T) {
	// The window of exactly two intervals and a stall of exactly 100 percent are valid.
	e, _, _ := testEnv()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root := t.TempDir()
	if err := run(ctx, []string{"-cgroup-root", root, "-interval", "10s", "-window", "20s", "-stall", "100", "-reread", "0.001"}, e); err != nil {
		t.Fatal(err)
	}
}

func TestTheRootIsChecked(t *testing.T) {
	e, _, _ := testEnv()
	var got string
	e.checkRoot = func(root string) error { got = root; return errors.New("not cgroup2") }
	err := run(context.Background(), []string{"-cgroup-root", "/x"}, e)
	if err == nil || err.Error() != "not cgroup2" || got != "/x" {
		t.Fatalf("got %v for root %q", err, got)
	}
}

func TestNewEnvChecksTheRealRoot(t *testing.T) {
	e := newEnv()
	if err := e.checkRoot(t.TempDir()); err == nil {
		t.Fatal("a temporary directory is no cgroup root")
	}
	if e.pageSize != os.Getpagesize() || e.getenv == nil || e.inCluster == nil {
		t.Fatalf("%+v", e)
	}
}

// fakeTree is a cgroup root with one limited leaf whose counters follow the clock.
type fakeTree struct {
	root, dir string
	start     time.Time
	// perSecond are the rates at which the counters grow.
	stallUs, pages, hits float64
}

func newFakeTree(t *testing.T, rel string) *fakeTree {
	t.Helper()
	f := &fakeTree{root: t.TempDir(), start: time.Now(), stallUs: 500_000, pages: 12_800 * 40 / 60.0, hits: 100}
	f.dir = filepath.Join(f.root, rel)
	if err := os.MkdirAll(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.put("memory.max", "52428800\n")
	f.put("memory.high", "max\n")
	f.put("cgroup.procs", "4242\n")
	f.put("cgroup.kill", "")
	f.update()
	return f
}

func (f *fakeTree) put(name, content string) {
	// Replaced atomically, so that the poll never reads a half written file.
	tmp := filepath.Join(f.root, ".tmp-"+name)
	_ = os.WriteFile(tmp, []byte(content), 0o644)
	_ = os.Rename(tmp, filepath.Join(f.dir, name))
}

func (f *fakeTree) update() {
	s := time.Since(f.start).Seconds()
	f.put("memory.pressure", fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", int64(s*f.stallUs*2), int64(s*f.stallUs)))
	f.put("memory.events.local", fmt.Sprintf("low 0\nhigh 0\nmax %d\noom 0\noom_kill 0\n", int64(s*f.hits)))
	f.put("memory.stat", fmt.Sprintf("anon 1\nfile 2\nworkingset_refault_file %d\n", int64(s*f.pages)))
}

func (f *fakeTree) killed() bool {
	b, _ := os.ReadFile(filepath.Join(f.dir, "cgroup.kill"))
	return string(b) == "1"
}

// drive keeps the counters growing until the test ends, and waits for the last write before the directory
// is removed.
func (f *fakeTree) drive(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			f.update()
			time.Sleep(5 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var fastFlags = []string{"-interval", "20ms", "-window", "400ms", "-log-level", "debug"}

func TestRunKillsAThrasherEndToEnd(t *testing.T) {
	f := newFakeTree(t, "system.slice/cscli.service")
	e, _, errOut := testEnv()
	protected := false
	e.protectSelf = func(*slog.Logger) { protected = true }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.drive(t)

	done := make(chan error, 1)
	go func() { done <- run(ctx, append([]string{"-cgroup-root", f.root}, fastFlags...), e) }()
	waitFor(t, "the kill", f.killed)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	log := errOut.String()
	for _, want := range []string{"started", "kill=true", "thrashing, killed", "system.slice/cscli.service", "limit=52428800"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
	if !protected {
		t.Error("the guard did not protect itself")
	}
	if strings.Contains(log, "dry run: decisions") {
		t.Errorf("the dry run notice was logged with -kill:\n%s", log)
	}
}

func TestRunDryRunDoesNotKill(t *testing.T) {
	f := newFakeTree(t, "system.slice/cscli.service")
	e, _, errOut := testEnv()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.drive(t)

	done := make(chan error, 1)
	go func() { done <- run(ctx, append([]string{"-cgroup-root", f.root, "-kill=false"}, fastFlags...), e) }()
	waitFor(t, "the dry run decision", func() bool { return strings.Contains(errOut.String(), "would kill (dry run)") })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if f.killed() {
		t.Fatal("cgroup.kill was written without -kill")
	}
	if !strings.Contains(errOut.String(), "dry run: decisions are only logged") {
		t.Fatalf("no dry run notice:\n%s", errOut)
	}
}

func TestRunKillsNothingExcluded(t *testing.T) {
	f := newFakeTree(t, "system.slice/sshd.service")
	e, _, errOut := testEnv()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.drive(t)

	done := make(chan error, 1)
	args := []string{"-cgroup-root", f.root, "-exclude", "kube-system/etcd-*", "-exclude", "/system.slice/sshd.service"}
	go func() { done <- run(ctx, append(args, fastFlags...), e) }()
	waitFor(t, "the exclusion", func() bool { return strings.Contains(errOut.String(), "thrashing, excluded, not killed") })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if f.killed() {
		t.Fatal("an excluded cgroup was killed")
	}
	if want := `exclude="/system.slice/sshd.service kube-system/etcd-*"`; !strings.Contains(errOut.String(), want) {
		t.Fatalf("the start line lacks %s:\n%s", want, errOut)
	}
}

func TestRunLeavesAHealthyCgroupAlone(t *testing.T) {
	f := newFakeTree(t, "system.slice/db.service")
	// 0.1 limit per minute and no stall: busy, not thrashing.
	f.stallUs, f.pages = 1000, 12_800*0.1/60
	e, _, errOut := testEnv()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	f.drive(t)
	if err := run(ctx, append([]string{"-cgroup-root", f.root, "-kill"}, fastFlags...), e); err != nil {
		t.Fatal(err)
	}
	if f.killed() || strings.Contains(errOut.String(), "thrashing") {
		t.Fatalf("a healthy cgroup was judged:\n%s", errOut)
	}
}

func TestRunWithAnUnreadableRootFailsOnThePollOnly(t *testing.T) {
	e, _, errOut := testEnv()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := run(ctx, append([]string{"-cgroup-root", filepath.Join(t.TempDir(), "gone")}, fastFlags...), e); err != nil {
		t.Fatalf("a poll that fails is logged, the daemon keeps running: %v", err)
	}
	if !strings.Contains(errOut.String(), "poll failed") {
		t.Fatalf("the failed poll was not logged:\n%s", errOut)
	}
}

func TestOnceWritesTheTable(t *testing.T) {
	f := newFakeTree(t, "system.slice/cscli.service")
	e, out, errOut := testEnv()
	e.protectSelf = func(*slog.Logger) { t.Error("-once must not touch oom_score_adj") }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.drive(t)
	if err := run(ctx, []string{"-cgroup-root", f.root, "-once", "-once-wait", "100ms", "-stall", "10"}, e); err != nil {
		t.Fatal(err)
	}
	table := out.String()
	for _, want := range []string{"STALL%", "REREAD/MIN", "LIMIT_HITS", "system.slice/cscli.service"} {
		if !strings.Contains(table, want) {
			t.Errorf("the table lacks %q:\n%s", want, table)
		}
	}
	if strings.Contains(errOut.String(), "started") {
		t.Errorf("-once must not start the daemon:\n%s", errOut)
	}
	if f.killed() {
		t.Fatal("-once decides nothing")
	}
}

func TestOnceWithAMissingRootFails(t *testing.T) {
	e, _, _ := testEnv()
	err := run(context.Background(), []string{"-cgroup-root", filepath.Join(t.TempDir(), "gone"), "-once", "-once-wait", "1ms"}, e)
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestKubernetesEnrichment(t *testing.T) {
	rel := "kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + cid1 + ".scope"
	f := newFakeTree(t, rel)

	var events atomic.Int32
	var event map[string]any
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(b, &event)
			mu.Unlock()
			events.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "{}")
			return
		}
		_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"web-1","namespace":"prod","uid":"`+uid+`"},
			"status":{"containerStatuses":[{"name":"app","containerID":"containerd://`+cid1+`"}]}}]}`)
	}))
	defer api.Close()

	e, _, errOut := testEnv()
	e.getenv = func(k string) string {
		return map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1", "NODE_NAME": "node-a"}[k]
	}
	var node string
	e.inCluster = func(n string) (*kube.Client, error) {
		node = n
		return &kube.Client{Base: api.URL, Node: n, HTTP: api.Client()}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.drive(t)
	done := make(chan error, 1)
	go func() { done <- run(ctx, append([]string{"-cgroup-root", f.root, "-kill"}, fastFlags...), e) }()
	waitFor(t, "the event", func() bool { return events.Load() > 0 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if node != "node-a" || !f.killed() {
		t.Fatalf("node %q, killed %v", node, f.killed())
	}
	for _, want := range []string{"kubernetes=true", "namespace=prod", "pod=web-1", "container=app"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, errOut)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if event["reason"] != "ThrashKilled" {
		t.Fatalf("event = %v", event)
	}
}

func TestKubernetesModes(t *testing.T) {
	cluster := func(k string) string {
		return map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1", "NODE_NAME": "node-a"}[k]
	}
	tests := []struct {
		name      string
		args      []string
		getenv    func(string) string
		wantCalls int
		wantErr   string
		wantLog   string
	}{
		{name: "outside a cluster nothing is asked", getenv: func(string) string { return "" }},
		{name: "a service host without a node name stays off", getenv: func(k string) string {
			return map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"}[k]
		}},
		{name: "in a cluster a failure only switches it off", getenv: cluster, wantCalls: 1, wantLog: "kubernetes enrichment is off"},
		{name: "-kubernetes turns the failure into an error", args: []string{"-kubernetes"}, getenv: cluster, wantCalls: 1, wantErr: "kubernetes enrichment: no token"},
		{name: "-kubernetes outside a cluster asks as well", args: []string{"-kubernetes"}, getenv: func(string) string { return "" }, wantCalls: 1, wantErr: "kubernetes enrichment"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _, errOut := testEnv()
			calls := 0
			e.getenv = tt.getenv
			e.inCluster = func(string) (*kube.Client, error) { calls++; return nil, errors.New("no token") }
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := run(ctx, append([]string{"-cgroup-root", t.TempDir()}, tt.args...), e)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
			if calls != tt.wantCalls {
				t.Fatalf("inCluster called %d times, want %d", calls, tt.wantCalls)
			}
			if tt.wantLog != "" && !strings.Contains(errOut.String(), tt.wantLog) {
				t.Fatalf("the log lacks %q:\n%s", tt.wantLog, errOut)
			}
		})
	}
}

func TestProtectSelfNeverFails(t *testing.T) {
	var buf syncBuffer
	// Lowering the score needs CAP_SYS_RESOURCE and /proc, so the outcome depends on the host. It must not panic
	// or return, and a failure is only logged at debug level.
	protectSelf(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if strings.Contains(buf.String(), "level=ERROR") || strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("a failure to protect must stay quiet: %s", buf.String())
	}
}
