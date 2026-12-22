// SPDX-License-Identifier: GPL-3.0-or-later

package guard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ruakij/thrashguard/internal/cgroup"
	"github.com/Ruakij/thrashguard/internal/kube"
)

const (
	mib      = 1 << 20
	step     = 10 * time.Second
	page     = 4096
	cid1     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cid2     = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	podUID   = "6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	podSlice = "kubepods-burstable-pod6f1b2c3d_4e5f_4a6b_8c7d_9e0f1a2b3c4d.slice"
)

// cg is a fake cgroup directory with cumulative counters.
type cg struct {
	t                  *testing.T
	dir                string
	stall, pages, hits uint64
}

func (c *cg) put(name, content string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

// advance adds to the counters and rewrites the files.
func (c *cg) advance(stall, pages, hits uint64) {
	c.stall += stall
	c.pages += pages
	c.hits += hits
	c.put("memory.pressure", fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", c.stall*2, c.stall))
	c.put("memory.events.local", fmt.Sprintf("low 0\nhigh 0\nmax %d\noom 0\noom_kill 0\n", c.hits))
	c.put("memory.stat", fmt.Sprintf("anon 1000\nfile 2000\nworkingset_refault_file %d\n", c.pages))
}

type env struct {
	t      *testing.T
	root   string
	g      *Guard
	log    *bytes.Buffer
	now    time.Time
	ids    map[string]uint64
	nextID uint64
}

func newEnv(t *testing.T, kill bool, enrich Enricher) *env {
	t.Helper()
	e := &env{t: t, root: t.TempDir(), log: &bytes.Buffer{}, now: time.Unix(1_000_000, 0), ids: map[string]uint64{}, nextID: 100}
	cfg := Config{Root: e.root, Interval: step, Window: 300 * time.Second, Stall: 0.10, Reread: 1.0, PageSize: page, Kill: kill}
	e.g = New(cfg, slog.New(slog.NewTextHandler(e.log, &slog.HandlerOptions{Level: slog.LevelDebug})), enrich)
	e.g.now = func() time.Time { return e.now }
	// The fake cgroups list made-up processes, one of which must not be the test itself.
	e.g.pid = 1
	// Inodes of deleted directories are reused by the filesystem, so the IDs are assigned by the test.
	e.g.scan.ID = func(p string, _ os.FileInfo) uint64 {
		if id, ok := e.ids[p]; ok {
			return id
		}
		e.nextID++
		e.ids[p] = e.nextID
		return e.nextID
	}
	return e
}

// cgroup creates a cgroup directory below the root.
func (e *env) cgroup(rel, memMax string, procs bool) *cg {
	e.t.Helper()
	dir := filepath.Join(e.root, rel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	c := &cg{t: e.t, dir: dir}
	c.put("memory.max", memMax+"\n")
	c.put("memory.high", "max\n")
	c.put("cgroup.kill", "")
	if procs {
		c.put("cgroup.procs", "4242\n")
	} else {
		c.put("cgroup.procs", "")
	}
	c.advance(0, 0, 0)
	return c
}

func (e *env) step() {
	e.t.Helper()
	if err := e.g.Step(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	e.now = e.now.Add(step)
}

func killed(c *cg) bool {
	b, _ := os.ReadFile(filepath.Join(c.dir, "cgroup.kill"))
	return string(b) == "1"
}

const limit50 = "52428800"

// thrash is one 10 s step of the cscli case: 25% stalled, 6 limits reread per minute, the limit hit.
func thrash(c *cg) { c.advance(2_500_000, 12_800, 5) }

func TestThrasherIsKilledOnceTheWindowIsCovered(t *testing.T) {
	e := newEnv(t, true, nil)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	first := -1
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
		if first < 0 && killed(c) {
			first = i
		}
	}
	// The first sample is taken at step 0 and the window is covered from 285 s, which is the sample of step 29
	// (290 s). Step 28 spans 280 s only.
	if first != 29 {
		t.Fatalf("killed at step %d, want 29\n%s", first, e.log)
	}
	if !strings.Contains(e.log.String(), "thrashing, killed") || !strings.Contains(e.log.String(), "cgroup=/system.slice/cscli.service") {
		t.Fatalf("log:\n%s", e.log)
	}
	for _, want := range []string{"limit=52428800", "stall_pct=25", "reread_per_min=6", "window="} {
		if !strings.Contains(e.log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, e.log)
		}
	}
}

func TestHealthyCgroupsAreNotKilled(t *testing.T) {
	e := newEnv(t, true, nil)
	// A database with a lot of stall but no reread of its limit, one that rereads but never hit its limit,
	// and a cgroup without a limit at all.
	db := e.cgroup("system.slice/db.service", "4294967296", true)
	noHit := e.cgroup("system.slice/nohit.service", limit50, true)
	free := e.cgroup("system.slice/free.service", "max", true)
	for i := 0; i < 50; i++ {
		e.step()
		db.advance(5_000_000, 100, 5)
		noHit.advance(2_500_000, 12_800, 0)
		free.advance(5_000_000, 100_000, 100)
	}
	for _, c := range []*cg{db, noHit, free} {
		if killed(c) {
			t.Fatalf("%s was killed\n%s", c.dir, e.log)
		}
	}
	if strings.Contains(e.log.String(), "free.service") {
		t.Fatal("a cgroup without a limit was looked at")
	}
}

func TestMemoryHighCountsAsLimit(t *testing.T) {
	e := newEnv(t, true, nil)
	c := e.cgroup("system.slice/high.service", "max", true)
	c.put("memory.high", limit50+"\n")
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
	}
	if !killed(c) {
		t.Fatalf("not killed\n%s", e.log)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	e := newEnv(t, false, nil)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
	}
	if killed(c) {
		t.Fatal("cgroup.kill was written in dry run")
	}
	if n := strings.Count(e.log.String(), "would kill (dry run)"); n != 1 {
		t.Fatalf("%d dry run decisions, want 1 (the window starts again after a decision)\n%s", n, e.log)
	}
}

func TestNewCgroupIDWithTheSamePathRestartsTheWindow(t *testing.T) {
	e := newEnv(t, true, nil)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 25; i++ {
		e.step()
		thrash(c)
	}
	// systemd starts the unit again: same path, new cgroup. The counters keep growing here, so only the ID
	// tells the old cgroup from the new one.
	e.ids[c.dir] = 9999
	first := -1
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
		if first < 0 && killed(c) {
			first = i
		}
	}
	if first != 29 {
		t.Fatalf("killed at step %d after the restart, want 29\n%s", first, e.log)
	}
}

func TestMissingMemoryStatKeys(t *testing.T) {
	e := newEnv(t, true, nil)
	// memory.stat without any workingset key (kernel before 5.9): never a reread, never a kill.
	old := e.cgroup("system.slice/old.service", limit50, true)
	// Without memory.stat at all the cgroup cannot be judged.
	none := e.cgroup("system.slice/none.service", limit50, true)
	// Only the file counter, as without swap: judged and killed.
	ok := e.cgroup("system.slice/ok.service", limit50, true)
	// Only the activated-page counters: they are not the signal, however large.
	restore := e.cgroup("system.slice/restore.service", limit50, true)
	// Only the anon counter: swap without file refaults still counts.
	anon := e.cgroup("system.slice/anon.service", limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(old)
		thrash(none)
		thrash(ok)
		thrash(restore)
		thrash(anon)
		old.put("memory.stat", "anon 1000\nfile 2000\n")
		_ = os.Remove(filepath.Join(none.dir, "memory.stat"))
		restore.put("memory.stat", fmt.Sprintf("anon 1\nworkingset_restore_file %d\nworkingset_restore_anon %d\n", restore.pages, restore.pages))
		anon.put("memory.stat", fmt.Sprintf("anon 1\nworkingset_refault_anon %d\n", anon.pages))
	}
	if killed(old) || killed(none) || killed(restore) {
		t.Fatalf("a cgroup without refault counters was killed\n%s", e.log)
	}
	if !killed(anon) {
		t.Fatalf("a cgroup with only the anon refault counter was not killed\n%s", e.log)
	}
	if !killed(ok) {
		t.Fatalf("a cgroup with only the file counter was not killed\n%s", e.log)
	}
}

// podTree builds a pod level limit with two containers below it.
func podTree(e *env) (pod, heavy, light *cg, rel string) {
	rel = "kubepods.slice/kubepods-burstable.slice/" + podSlice
	pod = e.cgroup(rel, limit50, false)
	heavy = e.cgroup(rel+"/cri-containerd-"+cid1+".scope", "max", true)
	light = e.cgroup(rel+"/cri-containerd-"+cid2+".scope", "max", true)
	return
}

func TestPodLevelLimitKillsTheHeaviestLeaf(t *testing.T) {
	e := newEnv(t, true, nil)
	pod, heavy, light, _ := podTree(e)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
		light.advance(0, 1_800, 0)
	}
	if !killed(heavy) {
		t.Fatalf("the heaviest leaf was not killed\n%s", e.log)
	}
	if killed(light) || killed(pod) {
		t.Fatalf("light=%v pod=%v, only the heaviest leaf may be killed\n%s", killed(light), killed(pod), e.log)
	}
	if !strings.Contains(e.log.String(), "target=/kubepods.slice/kubepods-burstable.slice/"+podSlice+"/cri-containerd-"+cid1+".scope") {
		t.Fatalf("log lacks the target:\n%s", e.log)
	}
}

func TestPodLevelLimitSkipsLeavesWithoutProcesses(t *testing.T) {
	e := newEnv(t, true, nil)
	pod, heavy, light, _ := podTree(e)
	heavy.put("cgroup.procs", "")
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
		light.advance(0, 1_800, 0)
	}
	if killed(heavy) || !killed(light) {
		t.Fatalf("heavy=%v light=%v\n%s", killed(heavy), killed(light), e.log)
	}
}

func TestPodLevelWindowStartsAgainAfterAKill(t *testing.T) {
	e := newEnv(t, true, nil)
	pod, heavy, light, _ := podTree(e)
	for i := 0; i < 36; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
		light.advance(0, 1_800, 0)
	}
	if !killed(heavy) || killed(light) {
		t.Fatalf("heavy=%v light=%v\n%s", killed(heavy), killed(light), e.log)
	}
}

// The thrashing container is restarted shortly before the window of the pod is covered. Its refaults stay in
// the counters of the pod while its own history is gone, and the sidecar has refaulted one page.
func TestPodLevelSidecarIsNotKilledForARestartedContainer(t *testing.T) {
	e := newEnv(t, true, nil)
	pod, heavy, sidecar, rel := podTree(e)
	e.step()
	for i := 1; i <= 40; i++ {
		if i < 28 {
			thrash(pod)
			heavy.advance(2_500_000, 12_800, 0)
		} else {
			pod.advance(0, 0, 0)
		}
		if i == 5 {
			sidecar.advance(0, 1, 0)
		}
		if i == 28 {
			if err := os.RemoveAll(heavy.dir); err != nil {
				t.Fatal(err)
			}
			heavy = e.cgroup(rel+"/cri-containerd-"+cid1[1:]+"0.scope", "max", true)
		}
		e.step()
		if killed(sidecar) {
			t.Fatalf("the sidecar was killed at %ds\n%s", i*10, e.log)
		}
	}
}

// CRI-O puts the limit on the scope of the container and the processes into a cgroup nested in it.
func TestLimitedContainerWithChildCgroupsIsJudged(t *testing.T) {
	e := newEnv(t, true, nil)
	rel := "kubepods.slice/kubepods-burstable.slice/" + podSlice + "/crio-" + cid1 + ".scope"
	scope := e.cgroup(rel, limit50, false)
	nested := e.cgroup(rel+"/container", "max", true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(scope)
		nested.advance(2_500_000, 12_800, 0)
	}
	if !killed(nested) || killed(scope) {
		t.Fatalf("nested=%v scope=%v, want the nested leaf killed\n%s", killed(nested), killed(scope), e.log)
	}
}

func TestLimitedParentInsideAContainerIsSkipped(t *testing.T) {
	e := newEnv(t, true, nil)
	rel := "kubepods.slice/kubepods-burstable.slice/" + podSlice + "/cri-containerd-" + cid1 + ".scope"
	slice := e.cgroup(rel+"/system.slice", limit50, false)
	svc := e.cgroup(rel+"/system.slice/db.service", "max", true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(slice)
		thrash(svc)
	}
	if killed(svc) {
		t.Fatalf("a limited parent inside a container was judged\n%s", e.log)
	}
}

// The stall of a cgroup's whole life must not count as stall of the window once it gets a limit of its own.
func TestALateLimitBelowAPodIsJudgedOnItsHistory(t *testing.T) {
	e := newEnv(t, true, nil)
	rel := "kubepods.slice/kubepods-burstable.slice/" + podSlice
	pod := e.cgroup(rel, "1073741824", false)
	c := e.cgroup(rel+"/cri-containerd-"+cid1+".scope", "max", true)
	c.advance(3_600_000_000, 0, 0)
	for i := 0; i < 60; i++ {
		var pages, hits uint64
		if i >= 40 {
			c.put("memory.max", limit50+"\n")
			pages, hits = 12_800, 1
		}
		pod.advance(0, 0, 0)
		c.advance(0, pages, hits)
		e.step()
		if killed(c) {
			t.Fatalf("killed at step %d with no stall in the window\n%s", i, e.log)
		}
	}
}

// cgroup.pressure=0 takes memory.pressure away, the refaults of a leaf still rank it below the pod limit, also
// when it has a limit of its own as under a pod level limit.
func TestALeafWithoutPressureIsStillRanked(t *testing.T) {
	for _, limit := range []string{"max", limit50} {
		t.Run(limit, func(t *testing.T) {
			e := newEnv(t, true, nil)
			pod, heavy, light, _ := podTree(e)
			heavy.put("memory.max", limit+"\n")
			light.put("memory.max", limit+"\n")
			for i := 0; i < 40; i++ {
				if err := os.Remove(filepath.Join(heavy.dir, "memory.pressure")); err != nil {
					t.Fatal(err)
				}
				e.step()
				thrash(pod)
				heavy.advance(0, 11_000, 0)
				light.advance(0, 1_800, 0)
			}
			if !killed(heavy) || killed(light) {
				t.Fatalf("heavy=%v light=%v\n%s", killed(heavy), killed(light), e.log)
			}
		})
	}
}

// The samples of a leaf without memory.pressure hold no stall, so none of them is a baseline for the stall once
// the file is there.
func TestPressureThatAppearsIsNoStall(t *testing.T) {
	e := newEnv(t, true, nil)
	rel := "kubepods.slice/kubepods-burstable.slice/" + podSlice
	pod := e.cgroup(rel, "1073741824", false)
	c := e.cgroup(rel+"/cri-containerd-"+cid1+".scope", "max", true)
	c.advance(3_600_000_000, 0, 0)
	for i := 0; i < 80; i++ {
		var pages, hits uint64
		pod.advance(0, 0, 0)
		if i >= 40 {
			c.put("memory.max", limit50+"\n")
			pages, hits = 12_800, 1
		}
		c.advance(0, pages, hits)
		if i < 40 {
			if err := os.Remove(filepath.Join(c.dir, "memory.pressure")); err != nil {
				t.Fatal(err)
			}
		}
		e.step()
		if killed(c) {
			t.Fatalf("killed at step %d with no stall in the window\n%s", i, e.log)
		}
	}
}

func TestKubepodsCgroupsAreNeverKilled(t *testing.T) {
	e := newEnv(t, true, nil)
	// A pod cgroup that is a leaf and has processes, and a leaf outside the pod that is not.
	pod := e.cgroup("kubepods.slice/kubepods-burstable.slice/"+podSlice, limit50, true)
	top := e.cgroup("kubepods.slice", limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		thrash(top)
	}
	if killed(pod) || killed(top) {
		t.Fatalf("pod=%v top=%v\n%s", killed(pod), killed(top), e.log)
	}
}

func TestNonLeafWithoutLeavesRestoringIsNotKilled(t *testing.T) {
	e := newEnv(t, true, nil)
	pod, heavy, light, _ := podTree(e)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 0, 0)
		light.advance(0, 0, 0)
	}
	if killed(heavy) || killed(light) || killed(pod) {
		t.Fatalf("nothing refaulted below the pod, nothing to kill\n%s", e.log)
	}
}

func TestLimitedParentsThatAreNotPodsAreSkipped(t *testing.T) {
	e := newEnv(t, true, nil)
	// kubepods.slice carries the allocatable of the node as its limit, and the qos slice and system.slice
	// are limited as well. Their children thrash and restore, but have no limit of their own.
	top := e.cgroup("kubepods.slice", limit50, false)
	qos := e.cgroup("kubepods.slice/kubepods-burstable.slice", limit50, false)
	pod := e.cgroup("kubepods.slice/kubepods-burstable.slice/"+podSlice, "max", false)
	heavy := e.cgroup("kubepods.slice/kubepods-burstable.slice/"+podSlice+"/cri-containerd-"+cid1+".scope", "max", true)
	sys := e.cgroup("system.slice", limit50, false)
	svc := e.cgroup("system.slice/db.service", "max", true)
	for i := 0; i < 40; i++ {
		e.step()
		for _, c := range []*cg{top, qos, sys} {
			thrash(c)
		}
		heavy.advance(0, 11_000, 0)
		svc.advance(0, 11_000, 0)
	}
	for name, c := range map[string]*cg{"kubepods": top, "qos": qos, "pod": pod, "heavy": heavy, "system": sys, "service": svc} {
		if killed(c) {
			t.Fatalf("%s was killed\n%s", name, e.log)
		}
	}
	if strings.Contains(e.log.String(), "cgroup=/kubepods.slice ") || strings.Contains(e.log.String(), "cgroup=/system.slice ") {
		t.Fatalf("a limited parent was judged:\n%s", e.log)
	}
}

func TestKillSkipsACgroupWhoseIDChanged(t *testing.T) {
	e := newEnv(t, true, nil)
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	// The real kill hook checks the ID again right before the write. The unit restarts between the
	// decision and the write, which the test plays by changing what the ID function reports.
	hook := e.g.kill
	e.g.kill = func(n *cgroup.Node) error {
		e.ids[c.dir] = 777
		return hook(n)
	}
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
	}
	if killed(c) {
		t.Fatalf("a replaced cgroup was killed\n%s", e.log)
	}
	if !strings.Contains(e.log.String(), "replaced by another one") {
		t.Fatalf("log:\n%s", e.log)
	}
}

type fakeEnrich struct {
	resolveErr error
	events     []string
	onResolve  func()
}

func (f *fakeEnrich) Pods(context.Context) (kube.Lookup, error) {
	if f.onResolve != nil {
		f.onResolve()
	}
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	return func(rel string) (kube.Workload, error) {
		container := ""
		if kube.ParsePath(rel).ContainerID == cid1 {
			container = "app"
		}
		return kube.Workload{Namespace: "prod", Pod: "web-1", PodUID: podUID, Container: container}, nil
	}, nil
}

// podContainer is the path of a container cgroup in the pod with the number i.
func podContainer(i int) string {
	return fmt.Sprintf("kubepods.slice/kubepods-pod%08x_0000_4000_8000_000000000000.slice/cri-containerd-%s.scope", i, cid1)
}

func (f *fakeEnrich) Event(_ context.Context, w kube.Workload, msg string) error {
	f.events = append(f.events, w.Namespace+"/"+w.Pod+": "+msg)
	return nil
}

func TestEnrichmentAddsThePodAndCreatesAnEvent(t *testing.T) {
	f := &fakeEnrich{}
	e := newEnv(t, true, f)
	pod, heavy, light, _ := podTree(e)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(pod)
		heavy.advance(0, 11_000, 0)
		light.advance(0, 1_800, 0)
	}
	if !killed(heavy) {
		t.Fatal("not killed")
	}
	for _, want := range []string{"namespace=prod", "pod=web-1", "container=app"} {
		if !strings.Contains(e.log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, e.log)
		}
	}
	if len(f.events) != 1 || !strings.HasPrefix(f.events[0], "prod/web-1: Killed ") {
		t.Fatalf("events = %q", f.events)
	}
}

func TestEnrichmentFailureNeverBlocksAKill(t *testing.T) {
	f := &fakeEnrich{resolveErr: errors.New("api server down")}
	e := newEnv(t, true, f)
	c := e.cgroup(podContainer(1), limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
	}
	if !killed(c) {
		t.Fatalf("not killed\n%s", e.log)
	}
	if len(f.events) != 0 {
		t.Fatalf("events = %q", f.events)
	}
}

func TestKillComesBeforeTheLookup(t *testing.T) {
	var e *env
	var c *cg
	wasKilled := false
	f := &fakeEnrich{onResolve: func() { wasKilled = killed(c) }}
	e = newEnv(t, true, f)
	c = e.cgroup(podContainer(1), limit50, true)
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
	}
	if !wasKilled {
		t.Fatal("the pod was looked up before cgroup.kill was written")
	}
}

// Pods share one list per poll, and a kill outside of pods waits for none.
func TestOneLookupPerPollAfterTheOtherKills(t *testing.T) {
	var svc *cg
	lists, killedFirst := 0, false
	f := &fakeEnrich{resolveErr: errors.New("api server down"), onResolve: func() {
		lists++
		killedFirst = killed(svc)
	}}
	e := newEnv(t, true, f)
	e.g.cfg.Exclude = exclusions(t, "kube-system/etcd-*")
	pods := []*cg{e.cgroup(podContainer(1), limit50, true), e.cgroup(podContainer(2), limit50, true)}
	svc = e.cgroup("system.slice/db.service", limit50, true)
	for i := 0; i < 40; i++ {
		before := lists
		e.step()
		if lists-before > 1 {
			t.Fatalf("%d lists in one poll", lists-before)
		}
		if lists > 0 && !killedFirst {
			t.Fatal("the pods were listed before the service was killed")
		}
		thrash(pods[0])
		thrash(pods[1])
		thrash(svc)
	}
	if lists == 0 || !killed(svc) {
		t.Fatalf("lists=%d killed=%v", lists, killed(svc))
	}
}

func TestAFailedLookupIsTriedAgainOnTheNextPoll(t *testing.T) {
	f := &fakeEnrich{resolveErr: errors.New("403 Forbidden")}
	e := newEnv(t, true, f)
	e.g.cfg.Exclude = exclusions(t, "kube-system/etcd-*")
	c := e.cgroup(podContainer(1), limit50, true)
	failed := -1
	for i := 0; i < 40; i++ {
		e.step()
		thrash(c)
		if killed(c) {
			if i != failed+1 {
				t.Fatalf("killed at step %d, the lookup failed at %d", i, failed)
			}
			break
		}
		if failed < 0 && e.count("may be excluded") == 1 {
			failed, f.resolveErr = i, nil
		}
	}
	if !killed(c) || !strings.Contains(e.log.String(), `may be excluded" cgroup=/`) {
		t.Fatalf("killed=%v\n%s", killed(c), e.log)
	}
	for _, line := range strings.Split(e.log.String(), "\n") {
		if strings.Contains(line, "may be excluded") && !strings.Contains(line, `err="403 Forbidden"`) {
			t.Fatalf("the warning lacks the error: %s", line)
		}
	}
}

// A pod and its container thrash and have one target. The raised limit of the pod decides nothing about the
// container, which is killed on the same poll.
func TestARaisedPodLimitDoesNotSpareAThrashingContainer(t *testing.T) {
	var pod *cg
	e := newEnv(t, true, &fakeEnrich{onResolve: func() { pod.put("memory.max", "max\n") }})
	e.g.cfg.Exclude = exclusions(t, "kube-system/etcd-*")
	pod, heavy, _, _ := podTree(e)
	heavy.put("memory.max", limit50+"\n")
	// Enough for one window, not for the second one that a reset would ask for.
	e.steps(40, pod, heavy)
	if !killed(heavy) || !strings.Contains(e.log.String(), "the limit is raised or gone") {
		t.Fatalf("killed=%v\n%s", killed(heavy), e.log)
	}
}

func TestALimitRaisedDuringTheLookupSparesTheCgroup(t *testing.T) {
	for _, limit := range []string{"max", "104857600"} {
		t.Run(limit, func(t *testing.T) {
			var c *cg
			e := newEnv(t, true, &fakeEnrich{onResolve: func() { c.put("memory.max", limit+"\n") }})
			e.g.cfg.Exclude = exclusions(t, "kube-system/etcd-*")
			c = e.cgroup(podContainer(1), limit50, true)
			e.steps(40, c)
			if killed(c) || !strings.Contains(e.log.String(), "the limit is raised or gone") {
				t.Fatalf("killed=%v\n%s", killed(c), e.log)
			}
		})
	}
}

func TestAnUnnamedCgroupIsForgottenWhenItIsGone(t *testing.T) {
	e := newEnv(t, true, &fakeEnrich{resolveErr: errors.New("api server down")})
	e.g.cfg.Exclude = exclusions(t, "kube-system/etcd-*")
	c := e.cgroup(podContainer(1), limit50, true)
	e.steps(40, c)
	if len(e.g.unnamed) != 1 {
		t.Fatalf("%d unnamed cgroups\n%s", len(e.g.unnamed), e.log)
	}
	if err := os.RemoveAll(c.dir); err != nil {
		t.Fatal(err)
	}
	e.step()
	if len(e.g.unnamed) != 0 {
		t.Fatalf("%d unnamed cgroups are left", len(e.g.unnamed))
	}
}

func TestKillFailureIsLogged(t *testing.T) {
	e := newEnv(t, true, nil)
	e.g.kill = func(*cgroup.Node) error { return errors.New("permission denied") }
	c := e.cgroup("system.slice/cscli.service", limit50, true)
	for i := 0; i < 35; i++ {
		e.step()
		thrash(c)
	}
	if !strings.Contains(e.log.String(), "kill failed") {
		t.Fatalf("log:\n%s", e.log)
	}
}

func TestTable(t *testing.T) {
	e := newEnv(t, false, nil)
	busy := e.cgroup("system.slice/busy.service", limit50, true)
	calm := e.cgroup("system.slice/calm.service", limit50, true)
	// The clock advances on every sample, the counters are bumped between them by a hook on the clock.
	e.g.now = func() time.Time {
		e.now = e.now.Add(20 * time.Second)
		busy.advance(10_000_000, 25_600, 3)
		calm.advance(100_000, 10, 0)
		return e.now
	}
	var out bytes.Buffer
	if err := e.g.Table(context.Background(), time.Millisecond, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "/system.slice/busy.service") || !strings.Contains(lines[2], "/system.slice/calm.service") {
		t.Fatalf("table:\n%s", out.String())
	}
	if !strings.Contains(lines[1], "true") {
		t.Fatalf("the busy cgroup matches the thresholds:\n%s", out.String())
	}
}
