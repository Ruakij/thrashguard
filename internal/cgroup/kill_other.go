// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package cgroup

import (
	"os"
	"path/filepath"
)

// openKill opens by path, as openat is not portable. The guard only kills on Linux.
func openKill(dir *os.File) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir.Name(), "cgroup.kill"), os.O_WRONLY, 0)
}
