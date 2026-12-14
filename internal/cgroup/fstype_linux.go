// SPDX-License-Identifier: GPL-3.0-or-later

package cgroup

import (
	"fmt"
	"syscall"
)

const cgroup2Magic = 0x63677270

// CheckV2 fails unless root is the mount point of a cgroup v2 hierarchy.
func CheckV2(root string) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(root, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", root, err)
	}
	if uint32(st.Type) != cgroup2Magic { //nolint:unconvert // the field type differs between architectures
		return fmt.Errorf("%s is not a cgroup2 mount (filesystem type 0x%x)", root, uint32(st.Type))
	}
	return nil
}
