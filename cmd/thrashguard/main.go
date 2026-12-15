// SPDX-License-Identifier: GPL-3.0-or-later

// Command thrashguard kills cgroups that thrash inside their own memory limit.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "thrashguard:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("thrashguard", flag.ContinueOnError)
	var (
		root     = fs.String("cgroup-root", "/sys/fs/cgroup", "mount point of the cgroup v2 hierarchy")
		interval = fs.Duration("interval", 10*time.Second, "time between two samples")
		window   = fs.Duration("window", 300*time.Second, "time all conditions must hold for")
		stall    = fs.Float64("stall", 10, "least memory stall in percent of the window (memory.pressure full)")
		reread   = fs.Float64("reread", 1.0, "least refaulted memory per minute, in multiples of the limit")
		kill     = fs.Bool("kill", false, "write to cgroup.kill; without it decisions are only logged")
		once     = fs.Bool("once", false, "sample twice, print the cgroups with the highest stall and reread, and exit")
		onceWait = fs.Duration("once-wait", 20*time.Second, "time between the two samples of -once")
		k8s      = fs.Bool("kubernetes", false, "require Kubernetes enrichment, which is otherwise used when KUBERNETES_SERVICE_HOST and NODE_NAME are set")
		logLevel = fs.String("log-level", "info", "debug, info, warn or error")
		showVer  = fs.Bool("version", false, "print the version and exit")
	)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVer {
		fmt.Println(version)
		return nil
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("-log-level: %w", err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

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
	if err := cgroup.CheckV2(*root); err != nil {
		return err
	}
	if err := cgroup.CheckPressure(*root); err != nil {
		return err
	}

	var enrich guard.Enricher
	nodeName := os.Getenv("NODE_NAME")
	if *k8s || (os.Getenv("KUBERNETES_SERVICE_HOST") != "" && nodeName != "") {
		c, err := kube.InCluster(nodeName)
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
		PageSize: uint64(os.Getpagesize()),
		Kill:     *kill,
	}, log, enrich)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		return g.Table(ctx, *onceWait, os.Stdout)
	}

	protectSelf(log)
	log.Info("started", "version", version, "cgroup_root", *root, "interval", *interval, "window", *window,
		"stall_pct", *stall, "reread_per_min", *reread, "kill", *kill, "kubernetes", enrich != nil)
	if !*kill {
		log.Info("dry run: decisions are only logged, -kill enables the kills")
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
