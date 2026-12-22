// SPDX-License-Identifier: GPL-3.0-or-later

// Package guard polls the cgroup tree, keeps the history of every limited cgroup and kills the ones that
// thrash inside their own memory limit.
package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/Ruakij/thrashguard/internal/cgroup"
	"github.com/Ruakij/thrashguard/internal/decision"
	"github.com/Ruakij/thrashguard/internal/kube"
)

const (
	resolveTimeout = 3 * time.Second
	eventTimeout   = 5 * time.Second
	tableRows      = 20
)

// Enricher names the pod behind a cgroup and reports a kill on it. Its failures never block a kill.
type Enricher interface {
	Resolve(ctx context.Context, rel string) (kube.Workload, error)
	Event(ctx context.Context, w kube.Workload, message string) error
}

// Config of the guard.
type Config struct {
	Root     string
	Interval time.Duration
	Window   time.Duration
	// Stall is the least share (0..1) of the window with all tasks stalled on memory.
	Stall float64
	// Reread is the least number of limits refaulted per minute.
	Reread   float64
	PageSize uint64
	// Kill enables the write to cgroup.kill. Without it decisions are only logged.
	Kill bool
}

// Guard is the poll loop.
type Guard struct {
	cfg     Config
	scan    *cgroup.Scanner
	tracker *decision.Tracker
	enrich  Enricher
	log     *slog.Logger
	now     func() time.Time
	// kill is replaceable for tests.
	kill func(n *cgroup.Node) error
}

// New returns a guard. enrich may be nil.
func New(cfg Config, log *slog.Logger, enrich Enricher) *Guard {
	g := &Guard{
		cfg:     cfg,
		scan:    &cgroup.Scanner{Root: cfg.Root},
		tracker: decision.NewTracker(cfg.Window),
		enrich:  enrich,
		log:     log,
		now:     time.Now,
	}
	g.kill = func(n *cgroup.Node) error { return cgroup.Kill(n.Dir, n.ID, g.scan.ID) }
	return g
}

func (g *Guard) params() decision.Params {
	return decision.Params{Window: g.cfg.Window, Stall: g.cfg.Stall, Reread: g.cfg.Reread, PageSize: g.cfg.PageSize}
}

// Run polls until the context ends.
func (g *Guard) Run(ctx context.Context) {
	t := time.NewTicker(g.cfg.Interval)
	defer t.Stop()
	for {
		if err := g.Step(ctx); err != nil {
			g.log.Error("poll failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type candidate struct {
	node  *cgroup.Node
	limit uint64
}

// judged reports whether a limited cgroup is judged: a leaf, or the cgroup of a pod or of a container, where
// Kubernetes puts a limit that applies to everything below. A container has child cgroups with CRI-O or
// with systemd inside it. Any other limited parent, such as kubepods.slice with the allocatable of the node
// or system.slice, says nothing about a single thrasher below it.
func judged(n *cgroup.Node) bool {
	return n.Leaf() || kube.PodLevel(n.Rel) || kube.ContainerLevel(n.Rel)
}

// sample reads the counters of every limited cgroup that is judged and of everything below a pod level one,
// as that ranks its leaves. A cgroup below may get a limit of its own later and is then judged on the history
// it already has, so that history needs all counters. One that lacks a counter is not judged but still ranks
// with its refaults.
func (g *Guard) sample(root *cgroup.Node, now time.Time) []candidate {
	var cands []candidate
	seen := map[uint64]struct{}{}
	var walk func(n *cgroup.Node, below bool)
	walk = func(n *cgroup.Node, below bool) {
		limit, limited := uint64(0), false
		if n != root {
			limit, limited = cgroup.MemoryLimit(n.Dir)
		}
		limited = limited && judged(n)
		if limited || below {
			c, err := cgroup.ReadCounters(n.Dir)
			if err != nil && limited {
				g.log.Debug("cannot read the counters of a limited cgroup", "cgroup", n.Rel, "err", err)
			}
			partial := err != nil && below
			if partial {
				c = cgroup.Counters{}
				c.RefaultPages, err = cgroup.ReadRefaultPages(n.Dir)
			}
			if err == nil {
				g.tracker.Add(n.ID, decision.Sample{At: now, Counters: c, Partial: partial})
				seen[n.ID] = struct{}{}
				if limited && !partial {
					cands = append(cands, candidate{n, limit})
				}
			}
		}
		for _, c := range n.Children {
			walk(c, below || limited)
		}
	}
	walk(root, false)
	g.tracker.Retain(seen)
	return cands
}

// Step samples once and acts on every cgroup that has thrashed for a whole window.
func (g *Guard) Step(ctx context.Context) error {
	root, err := g.scan.Tree()
	if err != nil {
		return err
	}
	cands := g.sample(root, g.now())
	handled := map[uint64]bool{}
	for _, c := range cands {
		v := decision.Evaluate(g.params(), c.limit, g.tracker.Series(c.node.ID))
		if g.log.Enabled(ctx, slog.LevelDebug) {
			g.log.Debug("candidate", g.verdictAttrs(c, v)...)
		}
		if v.Thrash {
			g.act(ctx, c, v, handled)
		}
	}
	return nil
}

func (g *Guard) verdictAttrs(c candidate, v decision.Verdict) []any {
	return []any{
		"cgroup", c.node.Rel,
		"limit", c.limit,
		"stall_pct", round1(v.Stall * 100),
		"reread_per_min", round1(v.Reread),
		"limit_hits", v.LimitHits,
		"window", v.Span.Round(time.Second),
	}
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }

// protected reports whether a cgroup is never killed: the root, anything with child cgroups, and the
// kubepods and pod cgroups of Kubernetes.
func protected(n *cgroup.Node) bool {
	return n.Rel == "/" || !n.Leaf() || kube.Protected(n.Rel)
}

// target picks the cgroup to kill for a thrashing candidate: the candidate itself when it is a leaf, else
// the leaf below it that refaulted the most pages over the window. There is none when the leaves that exist
// account for less than half of the candidate's refaults: the refaults of a removed cgroup, such as a
// restarted container, stay in the counters above it and point at no leaf that is left.
func (g *Guard) target(c candidate) *cgroup.Node {
	if c.node.Leaf() {
		if protected(c.node) || !cgroup.HasProcs(c.node.Dir) {
			return nil
		}
		return c.node
	}
	var best *cgroup.Node
	var bestDelta, sum uint64
	c.node.Walk(func(n *cgroup.Node) {
		if protected(n) {
			return
		}
		d := decision.RefaultDelta(g.tracker.Series(n.ID), g.cfg.Window)
		sum += d
		if d > bestDelta && cgroup.HasProcs(n.Dir) {
			best, bestDelta = n, d
		}
	})
	if sum < decision.RefaultDelta(g.tracker.Series(c.node.ID), g.cfg.Window)/2 {
		return nil
	}
	return best
}

func (g *Guard) act(ctx context.Context, c candidate, v decision.Verdict, handled map[uint64]bool) {
	// The window starts again after a decision. A killed leaf is a new cgroup when it restarts, a limited
	// cgroup above the leaves, or a dry run, would otherwise repeat the decision every poll.
	defer g.tracker.Reset(c.node.ID)

	t := g.target(c)
	if t == nil {
		g.log.Debug("thrashing cgroup has no target to kill", "cgroup", c.node.Rel)
		return
	}
	if handled[t.ID] {
		return
	}
	handled[t.ID] = true

	attrs := g.verdictAttrs(c, v)
	if t != c.node {
		attrs = append(attrs, "target", t.Rel)
	}

	// The kill comes first: naming the pod is a call to the API server that can be slow or fail.
	var killErr error
	if g.cfg.Kill {
		killErr = g.kill(t)
	}
	w := g.resolve(ctx, t.Rel, c.node.Rel)
	if w.Known() {
		attrs = append(attrs, "namespace", w.Namespace, "pod", w.Pod)
		if w.Container != "" {
			attrs = append(attrs, "container", w.Container)
		}
	}

	switch {
	case !g.cfg.Kill:
		g.log.Info("thrashing, would kill (dry run)", attrs...)
	case errors.Is(killErr, cgroup.ErrGone):
		g.log.Info("thrashing cgroup is already gone", attrs...)
	case errors.Is(killErr, cgroup.ErrReplaced):
		g.log.Info("thrashing cgroup was replaced by another one, not killed", append(attrs, "err", killErr)...)
	case killErr != nil:
		g.log.Error("thrashing, kill failed", append(attrs, "err", killErr)...)
	default:
		g.log.Info("thrashing, killed", attrs...)
		g.report(ctx, w, c, v, t)
	}
}

// resolve names the pod of the target, or of the limited cgroup when that is only a pod level one.
func (g *Guard) resolve(ctx context.Context, rels ...string) kube.Workload {
	if g.enrich == nil {
		return kube.Workload{}
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	for _, rel := range rels {
		w, err := g.enrich.Resolve(ctx, rel)
		if err != nil {
			g.log.Debug("cannot resolve the pod", "cgroup", rel, "err", err)
			return kube.Workload{}
		}
		if w.Known() {
			return w
		}
	}
	return kube.Workload{}
}

func (g *Guard) report(ctx context.Context, w kube.Workload, c candidate, v decision.Verdict, t *cgroup.Node) {
	if g.enrich == nil || !w.Known() {
		return
	}
	msg := fmt.Sprintf("Killed %s: it thrashed inside its memory limit of %d MiB, stalled on memory %.0f%% of %s and read %.1f times its limit per minute from disk",
		t.Rel, c.limit>>20, v.Stall*100, v.Span.Round(time.Second), v.Reread)
	ctx, cancel := context.WithTimeout(ctx, eventTimeout)
	defer cancel()
	if err := g.enrich.Event(ctx, w, msg); err != nil {
		g.log.Warn("cannot create the event", "pod", w.Pod, "namespace", w.Namespace, "err", err)
	}
}

// Table samples twice, wait apart, and prints the limited cgroups with the highest stall and reread, for
// choosing thresholds. It decides nothing.
func (g *Guard) Table(ctx context.Context, wait time.Duration, out io.Writer) error {
	var cands []candidate
	for i := 0; i < 2; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		root, err := g.scan.Tree()
		if err != nil {
			return err
		}
		cands = g.sample(root, g.now())
	}
	type row struct {
		c candidate
		v decision.Verdict
	}
	rows := make([]row, 0, len(cands))
	for _, c := range cands {
		rows = append(rows, row{c, decision.Evaluate(g.params(), c.limit, g.tracker.Series(c.node.ID))})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if a, b := rows[i].v, rows[j].v; a.Stall != b.Stall {
			return a.Stall > b.Stall
		}
		return rows[i].v.Reread > rows[j].v.Reread
	})
	if len(rows) > tableRows {
		rows = rows[:tableRows]
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STALL%\tREREAD/MIN\tLIMIT_HITS\tLIMIT_MIB\tMATCH\tCGROUP")
	for _, r := range rows {
		fmt.Fprintf(tw, "%.1f\t%.2f\t%d\t%d\t%v\t%s\n", r.v.Stall*100, r.v.Reread, r.v.LimitHits, r.c.limit>>20, r.v.Match, r.c.node.Rel)
	}
	return tw.Flush()
}
