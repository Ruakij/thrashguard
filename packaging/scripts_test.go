// SPDX-License-Identifier: GPL-3.0-or-later

// Package packaging_test runs the maintainer scripts of the deb against a fake systemctl.
package packaging_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// systemctl logs every call, and keeps in the file "enabled" whether the service is enabled.
const systemctl = `#!/bin/sh
echo "$*" >>"$STATE/calls"
case "$1" in
enable) : >"$STATE/enabled" ;;
disable) rm -f "$STATE/enabled" ;;
is-enabled) test -e "$STATE/enabled" ;;
esac
`

// run runs a script with the arguments of dpkg and returns the calls of systemctl.
func run(t *testing.T, state, script string, args ...string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(systemctl), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(state, "calls"))
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "STATE="+state, "DPKG_ROOT="+state)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", script, args, err, out)
	}
	calls, _ := os.ReadFile(filepath.Join(state, "calls"))
	return strings.ReplaceAll(strings.TrimSpace(string(calls)), " thrashguard.service", "")
}

func needSystemd(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("the scripts only act on a host that runs systemd")
	}
}

// touch creates an empty file below state.
func touch(t *testing.T, state, name string) string {
	t.Helper()
	p := filepath.Join(state, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const reenable = "var/lib/thrashguard.reenable"

// The enablement is the same with and without a running systemd, only then is the service started.
func TestPostinstall(t *testing.T) {
	_, err := os.Stat("/run/systemd/system")
	booted := err == nil
	for _, tt := range []struct {
		name            string
		files           []string
		args            []string
		enable, running string
	}{
		{"first install", nil, []string{"configure"}, "enable", "restart"},
		{"first install with an empty version", nil, []string{"configure", ""}, "enable", "restart"},
		{"upgrade", []string{"enabled"}, []string{"configure", "0.2.1"}, "", "restart"},
		{"upgrade of a disabled service", nil, []string{"configure", "0.2.1"}, "", "try-restart"},
		{"install over a removal that disabled it", []string{reenable}, []string{"configure", "0.2.1"}, "enable", "restart"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := t.TempDir()
			for _, f := range tt.files {
				touch(t, state, f)
			}
			var want []string
			if tt.enable != "" {
				want = append(want, tt.enable)
			}
			if booted {
				want = append(want, "daemon-reload", "is-enabled --quiet", tt.running)
			}
			if got := run(t, state, "postinstall.sh", tt.args...); got != strings.Join(want, "\n") {
				t.Fatalf("systemctl calls:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
			}
			if _, err := os.Stat(filepath.Join(state, reenable)); !os.IsNotExist(err) {
				t.Fatalf("the marker is left: %v", err)
			}
		})
	}
}

func TestPreinstall(t *testing.T) {
	if _, err := exec.LookPath("dpkg"); err != nil {
		t.Skip("needs dpkg to compare versions")
	}
	for _, tt := range []struct {
		args   []string
		marked bool
	}{
		{[]string{"install"}, false},
		{[]string{"install", "0.2.0", "0.3.0"}, true},
		{[]string{"install", "0.2.1", "0.3.0"}, true},
		{[]string{"install", "0.2.2", "0.3.0"}, false},
		{[]string{"install", "0.3.0", "0.3.0"}, false},
		{[]string{"upgrade", "0.2.1", "0.3.0"}, false},
	} {
		state := t.TempDir()
		if err := os.MkdirAll(filepath.Join(state, "var/lib"), 0o755); err != nil {
			t.Fatal(err)
		}
		run(t, state, "preinstall.sh", tt.args...)
		if _, err := os.Stat(filepath.Join(state, reenable)); (err == nil) != tt.marked {
			t.Errorf("%v: marked=%v, want %v", tt.args, err == nil, tt.marked)
		}
	}
}

func TestPreremove(t *testing.T) {
	needSystemd(t)
	if got := run(t, t.TempDir(), "preremove.sh", "remove"); got != "stop" {
		t.Errorf("remove: systemctl calls %q, want only a stop, the enablement stays", got)
	}
	if got := run(t, t.TempDir(), "preremove.sh", "upgrade", "0.3.0"); got != "" {
		t.Errorf("upgrade: systemctl calls %q, want none", got)
	}
}

func TestPostremove(t *testing.T) {
	state := t.TempDir()
	link := filepath.Join(state, "etc/systemd/system/multi-user.target.wants/thrashguard.service")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/lib/systemd/system/thrashguard.service", link); err != nil {
		t.Fatal(err)
	}
	run(t, state, "postremove.sh", "remove")
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("remove dropped the enablement: %v", err)
	}
	marker := touch(t, state, reenable)
	run(t, state, "postremove.sh", "purge")
	for _, f := range []string{link, marker} {
		if _, err := os.Lstat(f); !os.IsNotExist(err) {
			t.Fatalf("purge left %s: %v", f, err)
		}
	}
}
