// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package cgroup

import "errors"

// CheckV2 always fails: cgroup v2 exists on Linux only.
func CheckV2(string) error {
	return errors.New("cgroup v2 requires Linux")
}
