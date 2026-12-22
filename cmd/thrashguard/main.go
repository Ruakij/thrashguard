// SPDX-License-Identifier: GPL-3.0-or-later

// Command thrashguard kills cgroups that thrash inside their own memory limit.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Ruakij/thrashguard/internal/cgroup"
	"github.com/Ruakij/thrashguard/internal/guard"
	"github.com/Ruakij/thrashguard/internal/kube"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], newEnv())
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "thrashguard:", err)
		os.Exit(1)
	}
}

// env is everything run takes from the process around it, so that tests can replace it.
type env struct {
	getenv         func(string) string
	stdout, stderr io.Writer
	// checkRoot verifies the cgroup root before the first sample.
	checkRoot func(root string) error
	// inCluster builds the Kubernetes client for the node.
	inCluster func(node string) (*kube.Client, error)
	// protectSelf keeps the kernel OOM killer away from the guard.
	protectSelf func(*slog.Logger)
	pageSize    int
}

func newEnv() env {
	return env{
		getenv: os.Getenv, stdout: os.Stdout, stderr: os.Stderr,
		checkRoot: func(root string) error {
			if err := cgroup.CheckV2(root); err != nil {
				return err
			}
			return cgroup.CheckPressure(root)
		},
		inCluster:   kube.InCluster,
		protectSelf: protectSelf,
		pageSize:    os.Getpagesize(),
	}
}

// run parses the flags and runs the guard until the context ends.
func run(ctx context.Context, args []string, e env) error {
	fs := flag.NewFlagSet("thrashguard", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	var (
		root     = fs.String("cgroup-root", "/sys/fs/cgroup", "mount point of the cgroup v2 hierarchy")
		interval = fs.Duration("interval", 10*time.Second, "time between two samples")
		window   = fs.Duration("window", 300*time.Second, "time all conditions must hold for")
		stall    = fs.Float64("stall", 10, "least memory stall in percent of the window (memory.pressure full)")
		reread   = fs.Float64("reread", 1.0, "least refaulted memory per minute, in multiples of the limit")
		kill     = fs.Bool("kill", true, "write to cgroup.kill; -kill=false only logs the decisions (dry run)")
		once     = fs.Bool("once", false, "sample twice, print the cgroups with the highest stall and reread, and exit")
		onceWait = fs.Duration("once-wait", 20*time.Second, "time between the two samples of -once")
		k8s      = fs.Bool("kubernetes", false, "require Kubernetes enrichment, which is otherwise used when KUBERNETES_SERVICE_HOST and NODE_NAME are set")
		logLevel = fs.String("log-level", "info", "debug, info, warn or error")
		showVer  = fs.Bool("version", false, "print the version and exit")
	)
	var exclude guard.Exclusions
	fs.Func("exclude", "never kill what matches this glob: a cgroup path (starts with /, covers what is below it) or a pod as namespace/name; repeatable", exclude.Add)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	// Parsing stops at the first argument that is no flag, so "-kill false" would leave the kills on and drop
	// every flag behind it.
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q, a boolean flag takes its value as -kill=false", fs.Arg(0))
	}
	if *showVer {
		fmt.Fprintln(e.stdout, version)
		return nil
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("-log-level: %w", err)
	}
	log := slog.New(slog.NewTextHandler(e.stderr, &slog.HandlerOptions{Level: level}))

	switch {
	case *interval <= 0:
		return errors.New("-interval must be positive")
	case *window < 2**interval:
		return errors.New("-window must be at least two intervals")
	case *stall <= 0 || *stall > 100:
		return errors.New("-stall must be in (0, 100]")
	case *reread <= 0:
		return errors.New("-reread must be positive")
	}
	if err := e.checkRoot(*root); err != nil {
		return err
	}

	var enrich guard.Enricher
	nodeName := e.getenv("NODE_NAME")
	if *k8s || (e.getenv("KUBERNETES_SERVICE_HOST") != "" && nodeName != "") {
		c, err := e.inCluster(nodeName)
		if err != nil {
			if *k8s {
				return fmt.Errorf("kubernetes enrichment: %w", err)
			}
			log.Warn("kubernetes enrichment is off", "err", err)
		} else {
			enrich = c
		}
	}

	g := guard.New(guard.Config{
		Root:     *root,
		Interval: *interval,
		Window:   *window,
		Stall:    *stall / 100,
		Reread:   *reread,
		PageSize: uint64(e.pageSize),
		Kill:     *kill,
		Exclude:  exclude,
	}, log, enrich)

	if *once {
		return g.Table(ctx, *onceWait, e.stdout)
	}

	e.protectSelf(log)
	log.Info("started", "version", version, "cgroup_root", *root, "interval", *interval, "window", *window,
		"stall_pct", *stall, "reread_per_min", *reread, "kill", *kill, "kubernetes", enrich != nil, "exclude", exclude)
	if !*kill {
		log.Info("dry run: decisions are only logged, -kill=true enables the kills")
	}
	g.Run(ctx)
	return nil
}

// protectSelf keeps the kernel OOM killer away from the guard. Lowering the value needs CAP_SYS_RESOURCE,
// so it fails in a container without it, where the kubelet has set a low value for a critical pod anyway.
func protectSelf(log *slog.Logger) {
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte("-1000"), 0); err != nil {
		log.Debug("cannot lower oom_score_adj", "err", err)
	}
}
