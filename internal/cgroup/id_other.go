// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !unix

package cgroup

import "io/fs"

// FileID falls back to the path, which cannot tell a restarted cgroup from the one before it. The guard
// only runs on Linux, this keeps the package buildable elsewhere.
func FileID(path string, _ fs.FileInfo) uint64 {
	return pathID(path)
}
