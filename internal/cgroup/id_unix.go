// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package cgroup

import (
	"io/fs"
	"syscall"
)

// FileID identifies a cgroup by the inode of its directory. A path is reused when systemd starts a unit
// again, the inode of a new cgroup is not.
func FileID(path string, fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino) //nolint:unconvert // the field type differs between platforms
	}
	return pathID(path)
}
