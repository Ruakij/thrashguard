// SPDX-License-Identifier: GPL-3.0-or-later

package guard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ruakij/thrashguard/internal/cgroup"
	"github.com/Ruakij/thrashguard/internal/kube"
)

func (e *env) count(msg string) int { return strings.Count(e.log.String(), msg) }

// A node over 80 ticks: a thrasher, a healthy database, a thrasher that calms down in time, a unit that is
// removed, and one that restarts. Only the first is killed, and exactly once.
func TestSeveralCgroupsOverManyTicks(t *testing.T) {
	e := newEnv(t, true, nil)
	thrasher := e.cgroup("system.slice/cscli.service", limit50, true)
	db := e.cgroup("system.slice/db.service", limit50, true)
	calms := e.cgroup("system.slice/calms.service", limit50, true)
	removed := e.cgroup("system.slice/removed.service", limit50, true)
	restarts := e.cgroup("system.slice/restarts.service", limit50, true)

	for i := 0; i < 80; i++ {
		e.step()
		thrash(thrasher)
		// 0.1 limit per minute, no stall: busy but healthy.
		db.advance(50_000, 213, 1)
		if i < 8 {
			thrash(calms)
		} else {
			calms.advance(0, 0, 0)
		}
		if i < 20 {
			thrash(removed)
		}
		if i == 20 {
			if err := os.RemoveAll(removed.dir); err != nil {
				t.Fatal(err)
			}
		}
		// A restart: a new directory with an ID of its own and counters that start at zero again.
		if i%20 == 19 {
			if err := os.RemoveAll(restarts.dir); err != nil {
				t.Fatal(err)
			}
			delete(e.ids, restarts.dir)
			restarts = e.cgroup("system.slice/restarts.service", limit50, true)
		}
		thrash(restarts)
	}
	if !killed(thrasher) {
		t.Fatalf("the thrasher survived\n%s", e.log)
	}
	if killed(db) || killed(calms) || killed(restarts) {
		t.Fatalf("db=%v calms=%v restarts=%v\n%s", killed(db), killed(calms), killed(restarts), e.log)
	}
	if n := e.count("thrashing, killed"); n != 2 {
		// The window starts again after the first kill, and the thrasher refills it by tick 58.
		t.Fatalf("%d kills, want 2: one per full window\n%s", n, e.log)
	}
	if n := e.g.tracker.Len(); n != 4 {
		t.Fatalf("the tracker keeps %d cgroups, want the 4 that exist", n)
	}
}

func TestAThrashThatEndsBeforeTheWindowIsCoveredIsNotKilled(t *testing.T) {
	e := newEnv(t, true, nil)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 80; i++ {
		e.step()
		// 100 s of thrash, then quiet. The average over any window of 300 s stays below the stall threshold.
		if i < 10 {
			thrash(c)
		} else {
			c.advance(0, 0, 0)
		}
	}
	if killed(c) {
		t.Fatalf("a thrash of 100 s was killed\n%s", e.log)
	}
}

// The share of the window decides, not the last interval: a cgroup that thrashes for 4 of 5 minutes is killed,
// one that stalls for 2 of 5 minutes only is not (stall 10% needs 30 s of the 300 s, so test the rate).
func TestStallIsAveragedOverTheWindow(t *testing.T) {
	e := newEnv(t, true, nil)
	spiky := e.cgroup("system.slice/spiky.service", limit50, true)
	steady := e.cgroup("system.slice/steady.service", limit50, true)
	for i := 0; i < 80; i++ {
		e.step()
		// One in five ticks stalls for the whole interval: 20% on average, in bursts of 10 s.
		if i%5 == 0 {
			spiky.advance(10_000_000, 12_800*5, 5)
		} else {
			spiky.advance(0, 0, 0)
		}
		// 9% on average, in every tick.
		steady.advance(900_000, 12_800, 5)
	}
	if !killed(spiky) {
		t.Fatalf("a stall of 20%% on average was not killed\n%s", e.log)
	}
	if killed(steady) {
		t.Fatalf("a stall of 9%% was killed\n%s", e.log)
	}
}

// A short, heavy thrash keeps the averages over the window above the thresholds long after it is over.
func TestARecoveredCgroupIsNotKilled(t *testing.T) {
	for name, tt := range map[string]struct {
		thrashTicks int
		thrash      func(*cg)
		recover     func(*cg)
	}{
		"60 s at 60% stall, then idle": {
			thrashTicks: 6,
			thrash:      func(c *cg) { c.advance(6_000_000, 12_800*2, 5) },
			recover:     func(c *cg) { c.advance(0, 0, 0) },
		},
		"the limit is raised after 4 minutes": {
			thrashTicks: 24,
			thrash:      thrash,
			recover: func(c *cg) {
				c.put("memory.max", "104857600\n")
				c.advance(0, 0, 0)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true, nil)
			c := e.cgroup("system.slice/a.service", limit50, true)
			e.step()
			for i := 1; i <= 80; i++ {
				if i <= tt.thrashTicks {
					tt.thrash(c)
				} else {
					tt.recover(c)
				}
				e.step()
				if killed(c) {
					t.Fatalf("killed at %ds\n%s", i*10, e.log)
				}
			}
		})
	}
}

func TestCounterThatGoesBackwardsIsNoThrash(t *testing.T) {
	e := newEnv(t, true, nil)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 45; i++ {
		e.step()
		if i == 20 {
			// Counters of a cgroup that was reset in place.
			c.stall, c.pages, c.hits = 0, 0, 0
			c.advance(0, 0, 0)
			continue
		}
		thrash(c)
	}
	if killed(c) {
		t.Fatalf("a counter reset was judged as a thrash\n%s", e.log)
	}
}

// The page size is a parameter: with 64 KiB pages 800 refaults per tick are enough for 6 limits per minute.
func TestThePageSizeScalesTheReread(t *testing.T) {
	for _, tt := range []struct {
		page uint64
		kill bool
	}{{4096, false}, {65536, true}} {
		e := newEnv(t, true, nil)
		e.g.cfg.PageSize = tt.page
		c := e.cgroup("system.slice/cscli.service", limit50, true)
		for i := 0; i < 40; i++ {
			e.step()
			c.advance(2_500_000, 800, 5)
		}
		if killed(c) != tt.kill {
			t.Fatalf("page size %d: killed = %v\n%s", tt.page, killed(c), e.log)
		}
	}
}

func TestRefaultCountersDecideNotRestoreCounters(t *testing.T) {
	e := newEnv(t, true, nil)
	refault := e.cgroup("system.slice/refault.service", limit50, true)
	restore := e.cgroup("system.slice/restore.service", limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(refault)
		thrash(restore)
		restore.put("memory.stat", fmt.Sprintf("workingset_restore_file %d\n", restore.pages))
	}
	if !killed(refault) || killed(restore) {
		t.Fatalf("refault=%v restore=%v\n%s", killed(refault), killed(restore), e.log)
	}
}

func TestPodLevelWindowStartsAgainAfterEveryDecision(t *testing.T) {
	e := newEnv(t, true, nil)
	pod, heavy, light, _ := podTree(e)
	for i := 0; i < 65; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
		light.advance(0, 1_800, 0)
	}
	if n := e.count("thrashing, killed"); n != 2 {
		t.Fatalf("%d decisions in 650 s, want 2: one per window, not one per poll\n%s", n, e.log)
	}
	if killed(light) {
		t.Fatal("the light leaf was killed")
	}
}

// A limited pod cgroup and a limited leaf below it that both thrash name the same target: one kill.
func TestTwoLimitedCgroupsWithTheSameTargetKillOnce(t *testing.T) {
	e := newEnv(t, true, nil)
	rel := "kubepods.slice/kubepods-burstable.slice/" + podSlice
	pod := e.cgroup(rel, limit50, false)
	leaf := e.cgroup(rel+"/cri-containerd-"+cid1+".scope", limit50, true)
	for i := 0; i < 32; i++ {
		e.step()
		thrash(pod)
		thrash(leaf)
	}
	if n := e.count("thrashing, killed"); n != 1 || !killed(leaf) {
		t.Fatalf("%d kills\n%s", n, e.log)
	}
}

func TestKillOfAGoneCgroupIsNotAnError(t *testing.T) {
	e := newEnv(t, true, nil)
	e.g.kill = func(*cgroup.Node) error { return cgroup.ErrGone }
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 35; i++ {
		e.step()
		thrash(c)
	}
	if !strings.Contains(e.log.String(), "already gone") || strings.Contains(e.log.String(), "level=ERROR") {
		t.Fatalf("log:\n%s", e.log)
	}
}

func TestUnreadableCountersAreSkipped(t *testing.T) {
	e := newEnv(t, true, nil)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
		// The file vanishes while the cgroup is being removed.
		if i == 20 {
			_ = os.Remove(filepath.Join(c.dir, "memory.events.local"))
		}
		if i == 21 {
			c.advance(0, 0, 0)
		}
	}
	if !strings.Contains(e.log.String(), "cannot read the counters") {
		t.Fatalf("log:\n%s", e.log)
	}
}

func TestStepFailsOnAMissingRoot(t *testing.T) {
	e := newEnv(t, true, nil)
	e.g.cfg.Root = filepath.Join(e.root, "gone")
	e.g.scan.Root = e.g.cfg.Root
	if err := e.g.Step(context.Background()); err == nil {
		t.Fatal("a root that does not exist must fail the poll")
	}
}

func TestRootIsNeverJudged(t *testing.T) {
	e := newEnv(t, true, nil)
	root := &cg{t: t, dir: e.root}
	root.put("memory.max", limit50)
	root.advance(0, 0, 0)
	root.put("cgroup.procs", "1\n")
	root.put("cgroup.kill", "")
	for i := 0; i < 40; i++ {
		e.step()
		thrash(root)
	}
	if killed(root) || e.count("candidate") != 0 {
		t.Fatalf("the root cgroup was judged\n%s", e.log)
	}
}

func TestRunPollsUntilTheContextEnds(t *testing.T) {
	e := newEnv(t, false, nil)
	e.cgroup("system.slice/cscli.service", limit50, true)
	var polls atomic.Int32
	e.g.cfg.Interval = 5 * time.Millisecond
	e.g.now = func() time.Time { polls.Add(1); return time.Now() }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.g.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for polls.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the context ended")
	}
	if polls.Load() < 4 {
		t.Fatalf("only %d polls", polls.Load())
	}
}

func TestRunLogsAFailedPollAndContinues(t *testing.T) {
	e := newEnv(t, false, nil)
	e.g.cfg.Interval = 5 * time.Millisecond
	e.g.scan.Root = filepath.Join(e.root, "gone")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	e.g.Run(ctx)
	if e.count("poll failed") < 2 {
		t.Fatalf("log:\n%s", e.log)
	}
}

type recordingEnrich struct {
	fakeEnrich
	eventErr error
	resolves []string
}

func (r *recordingEnrich) Resolve(ctx context.Context, rel string) (kube.Workload, error) {
	r.resolves = append(r.resolves, rel)
	return r.fakeEnrich.Resolve(ctx, rel)
}

func (r *recordingEnrich) Event(ctx context.Context, w kube.Workload, msg string) error {
	if r.eventErr != nil {
		return r.eventErr
	}
	return r.fakeEnrich.Event(ctx, w, msg)
}

func TestEventFailureIsLoggedAndTheKillStands(t *testing.T) {
	f := &recordingEnrich{eventErr: errors.New("events is forbidden")}
	e := newEnv(t, true, f)
	_, heavy, _, _ := podTree(e)
	pod := e.cgroupAt(heavy)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
	}
	if !killed(heavy) || !strings.Contains(e.log.String(), "cannot create the event") || !strings.Contains(e.log.String(), "events is forbidden") {
		t.Fatalf("log:\n%s", e.log)
	}
}

// cgroupAt returns the cgroup of the pod above a leaf, as it was created by podTree.
func (e *env) cgroupAt(leaf *cg) *cg {
	return &cg{t: e.t, dir: filepath.Dir(leaf.dir)}
}

func TestEventMessageNamesTheNumbers(t *testing.T) {
	f := &fakeEnrich{}
	e := newEnv(t, true, f)
	pod, heavy, _, _ := podTree(e)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
	}
	if len(f.events) != 1 {
		t.Fatalf("events = %q", f.events)
	}
	for _, want := range []string{"prod/web-1", "memory limit of 50 MiB", "stalled on memory 25%", "6.0 times its limit per minute", cid1} {
		if !strings.Contains(f.events[0], want) {
			t.Errorf("the event lacks %q: %s", want, f.events[0])
		}
	}
}

func TestNoEventForAnUnknownWorkloadOrADryRun(t *testing.T) {
	f := &fakeEnrich{}
	e := newEnv(t, true, f)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
	}
	if !killed(c) || len(f.events) != 0 {
		t.Fatalf("events = %q", f.events)
	}

	dry := &fakeEnrich{}
	e = newEnv(t, false, dry)
	_, heavy, _, _ := podTree(e)
	pod := e.cgroupAt(heavy)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
	}
	if len(dry.events) != 0 || !strings.Contains(e.log.String(), "namespace=prod") {
		t.Fatalf("a dry run names the pod and creates no event: %q\n%s", dry.events, e.log)
	}
}

func TestTableOrdersAndCapsTheRows(t *testing.T) {
	e := newEnv(t, false, nil)
	var cgs []*cg
	for i := 0; i < 25; i++ {
		cgs = append(cgs, e.cgroup(fmt.Sprintf("system.slice/u%02d.service", i), limit50, true))
	}
	e.g.now = func() time.Time {
		e.now = e.now.Add(20 * time.Second)
		for i, c := range cgs {
			c.advance(uint64(i)*100_000, uint64(i)*100, 1)
		}
		return e.now
	}
	var out bytes.Buffer
	if err := e.g.Table(context.Background(), time.Millisecond, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1+tableRows {
		t.Fatalf("%d lines, want the header and %d rows", len(lines), tableRows)
	}
	if !strings.Contains(lines[1], "u24.service") || !strings.Contains(lines[tableRows], "u05.service") {
		t.Fatalf("rows are not ordered by stall:\n%s", out.String())
	}
}

func TestTableShowsRefaultsNotRestores(t *testing.T) {
	e := newEnv(t, false, nil)
	a := e.cgroup("system.slice/refaults.service", limit50, true)
	b := e.cgroup("system.slice/restores.service", limit50, true)
	e.g.now = func() time.Time {
		e.now = e.now.Add(60 * time.Second)
		a.advance(0, 12_800, 1)
		b.advance(0, 12_800, 1)
		b.put("memory.stat", fmt.Sprintf("workingset_restore_file %d\n", b.pages))
		return e.now
	}
	var out bytes.Buffer
	if err := e.g.Table(context.Background(), time.Millisecond, &out); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(out.String(), "\n") {
		switch {
		case strings.Contains(line, "refaults.service") && !strings.Contains(line, "1.00"):
			t.Errorf("one limit per minute of refaults expected:\n%s", out.String())
		case strings.Contains(line, "restores.service") && !strings.Contains(line, " 0.00 "):
			t.Errorf("restore counters must not count:\n%s", out.String())
		}
	}
}

func TestTableStopsWithTheContext(t *testing.T) {
	e := newEnv(t, false, nil)
	e.cgroup("system.slice/cscli.service", limit50, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.g.Table(ctx, time.Hour, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestTableFailsOnAMissingRoot(t *testing.T) {
	e := newEnv(t, false, nil)
	e.g.scan.Root = filepath.Join(e.root, "gone")
	if err := e.g.Table(context.Background(), time.Millisecond, io.Discard); err == nil {
		t.Fatal("expected an error")
	}
	// The second sample fails when the root disappears in between.
	e = newEnv(t, false, nil)
	calls := 0
	e.g.now = func() time.Time {
		calls++
		_ = os.RemoveAll(e.root)
		return e.now
	}
	if err := e.g.Table(context.Background(), time.Millisecond, io.Discard); err == nil || calls != 1 {
		t.Fatalf("got %v after %d samples", err, calls)
	}
}

func TestNewDefaultsToTheRealKill(t *testing.T) {
	root := t.TempDir()
	g := New(Config{Root: root, Interval: time.Second, Window: time.Minute, PageSize: 4096}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	n := &cgroup.Node{Dir: root, ID: 1}
	if err := g.kill(n); !errors.Is(err, cgroup.ErrReplaced) && err == nil {
		t.Fatalf("the real kill must check the ID of %s: %v", root, err)
	}
}
