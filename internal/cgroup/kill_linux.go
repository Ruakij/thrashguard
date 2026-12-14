// SPDX-License-Identifier: GPL-3.0-or-later

package cgroup

import (
	"os"
	"syscall"
)

// openKill opens cgroup.kill relative to the directory descriptor, so the file belongs to the directory that
// was checked and not to whatever the path points at later.
func openKill(dir *os.File) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), "cgroup.kill", syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: dir.Name() + "/cgroup.kill", Err: err}
	}
	return os.NewFile(uintptr(fd), dir.Name()+"/cgroup.kill"), nil
}
