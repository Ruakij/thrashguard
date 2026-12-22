// SPDX-License-Identifier: GPL-3.0-or-later

package guard

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func exclusions(t *testing.T, patterns ...string) Exclusions {
	t.Helper()
	var x Exclusions
	for _, p := range patterns {
		if err := x.Add(p); err != nil {
			t.Fatalf("%q: %v", p, err)
		}
	}
	return x
}

func TestExclusionPatternsAreChecked(t *testing.T) {
	for _, p := range []string{"", "sshd.service", "a/b/c", "/system.slice/", "/system.slice//a", "kube-system/", "/a[", "ns/a[", "ns/*["} {
		var x Exclusions
		if err := x.Add(p); err == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}

func TestExclusionMatching(t *testing.T) {
	x := exclusions(t, "/system.slice/ssh*.service", "/user.slice/*/app", "kube-system/etcd-*")
	for rel, want := range map[string]bool{
		"/system.slice/sshd.service":       true,
		"/system.slice/ssh.service":        true,
		"/system.slice/sshd.service/child": true,
		"/system.slice/db.service":         false,
		"/system.slice":                    false,
		"/user.slice/u1/app":               true,
		"/user.slice/u1/x/app":             false,
		"/":                                false,
	} {
		if _, got := x.cgroup(rel); got != want {
			t.Errorf("cgroup(%q) = %v", rel, got)
		}
	}
	for pod, want := range map[string]bool{"kube-system/etcd-n1": true, "kube-system/coredns": false, "other/etcd-n1": false} {
		namespace, name, _ := strings.Cut(pod, "/")
		if _, got := x.pod(namespace, name); got != want {
			t.Errorf("pod(%q) = %v", pod, got)
		}
	}
}

func TestAPathWithoutItsSlashIsRefused(t *testing.T) {
	for _, p := range []string{"system.slice/sshd.service", "user.slice/u1/app"} {
		var x Exclusions
		if err := x.Add(p); err == nil || !strings.Contains(err.Error(), `"/`+p+`"`) {
			t.Errorf("%q: got %v, want an error that names the slash", p, err)
		}
	}
}

// systemd escapes a "-" inside a part of a unit name as \x2d.
func TestExclusionPathsKeepTheirBackslashes(t *testing.T) {
	const rel = `/system.slice/system-pg.slice/pg@my\x2ddb.service`
	for _, p := range []string{rel, `/system.slice/*/pg@my\x2d*.service`} {
		x := exclusions(t, p)
		if got, ok := x.cgroup(rel); !ok || got != p || x.String() != p {
			t.Errorf("%q: cgroup() = %q %v, String() = %q", p, got, ok, x.String())
		}
	}
}

// steps runs n ticks in which every given cgroup thrashes.
func (e *env) steps(n int, thrashing ...*cg) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		e.step()
		for _, c := range thrashing {
			thrash(c)
		}
	}
}

func TestAnExcludedCgroupIsNotKilled(t *testing.T) {
	for _, kill := range []bool{true, false} {
		e := newEnv(t, kill, nil)
		e.g.cfg.Exclude = exclusions(t, "/system.slice/sshd.service")
		sshd := e.cgroup("system.slice/sshd.service", limit50, true)
		db := e.cgroup("system.slice/db.service", limit50, true)
		e.steps(40, sshd, db)
		if killed(sshd) || killed(db) != kill {
			t.Fatalf("kill=%v: sshd=%v db=%v\n%s", kill, killed(sshd), killed(db), e.log)
		}
		if n := e.count("excluded, not killed"); n != 1 || !strings.Contains(e.log.String(), "exclude=/system.slice/sshd.service") {
			t.Fatalf("%d exclusions logged\n%s", n, e.log)
		}
	}
}

func TestTheOwnCgroupIsNeverKilled(t *testing.T) {
	e := newEnv(t, true, nil)
	own := e.cgroup("system.slice/thrashguard.service", limit50, true)
	own.put("cgroup.procs", "17\n1\n")
	e.steps(40, own)
	if killed(own) || !strings.Contains(e.log.String(), `exclude="own cgroup"`) {
		t.Fatalf("killed=%v\n%s", killed(own), e.log)
	}
}

func TestNewKnowsItsOwnPID(t *testing.T) {
	if g := New(Config{}, nil, nil); g.pid != os.Getpid() {
		t.Fatalf("pid = %d", g.pid)
	}
}

// The excluded container causes the thrash of the pod: the other one is no substitute, also while the excluded
// one has no process.
func TestNoSubstituteForAnExcludedLeaf(t *testing.T) {
	for _, procs := range []string{"4242\n", ""} {
		e := newEnv(t, true, nil)
		pod, heavy, light, rel := podTree(e)
		e.g.cfg.Exclude = exclusions(t, "/"+rel+"/cri-containerd-"+cid1+".scope")
		heavy.put("cgroup.procs", procs)
		for i := 0; i < 40; i++ {
			e.step()
			thrash(pod)
			heavy.advance(0, 11_000, 0)
			light.advance(0, 1_800, 0)
		}
		if killed(heavy) || killed(light) {
			t.Fatalf("procs %q: heavy=%v light=%v\n%s", procs, killed(heavy), killed(light), e.log)
		}
	}
}

func TestPodExclusions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		pattern string
		enrich  Enricher
		killed  bool
		log     string
	}{
		{"excluded by name", "prod/web-*", &fakeEnrich{}, false, "pod=web-1 container=app exclude=prod/web-*"},
		{"another pod", "prod/db-*", &fakeEnrich{}, true, "thrashing, killed"},
		{"the lookup fails", "prod/db-*", &fakeEnrich{resolveErr: errors.New("api down")}, false, "may be excluded"},
		{"no enrichment", "prod/db-*", nil, false, "may be excluded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, true, tt.enrich)
			e.g.cfg.Exclude = exclusions(t, tt.pattern)
			pod, heavy, light, _ := podTree(e)
			for i := 0; i < 70; i++ {
				e.step()
				thrash(pod)
				heavy.advance(0, 11_000, 0)
				light.advance(0, 1_800, 0)
			}
			if killed(heavy) != tt.killed || killed(light) {
				t.Fatalf("heavy=%v light=%v\n%s", killed(heavy), killed(light), e.log)
			}
			if !strings.Contains(e.log.String(), tt.log) {
				t.Fatalf("log lacks %q:\n%s", tt.log, e.log)
			}
			// Two windows of thrash: an unknown pod is reported once.
			if n := e.count("may be excluded"); n > 1 {
				t.Fatalf("an unknown pod was logged %d times\n%s", n, e.log)
			}
		})
	}
}

// Outside Kubernetes there is no pod name to know, so pod exclusions change nothing.
func TestPodExclusionsLeaveOtherCgroupsAlone(t *testing.T) {
	e := newEnv(t, true, nil)
	e.g.cfg.Exclude = exclusions(t, "kube-system/etcd-*")
	c := e.cgroup("system.slice/db.service", limit50, true)
	e.steps(40, c)
	if !killed(c) {
		t.Fatalf("not killed\n%s", e.log)
	}
}

func TestPodExclusionsWithoutEnrichmentAreWarnedAbout(t *testing.T) {
	var log bytes.Buffer
	New(Config{Exclude: exclusions(t, "a/b")}, slog.New(slog.NewTextHandler(&log, nil)), nil)
	if !strings.Contains(log.String(), "without Kubernetes enrichment") {
		t.Fatalf("log: %q", &log)
	}
}
