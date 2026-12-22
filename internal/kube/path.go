// SPDX-License-Identifier: GPL-3.0-or-later

// Package kube maps cgroup paths to pods and reports on them, with a plain HTTP client against the API server.
package kube

import (
	"path"
	"regexp"
	"strings"
)

// PathInfo is what a cgroup path says about Kubernetes.
type PathInfo struct {
	// Pod is true for every path inside the kubepods hierarchy, including its slices and pod cgroups.
	Pod bool
	// PodUID is empty for the kubepods cgroups above the pod level.
	PodUID string
	// ContainerID is empty at pod level and above.
	ContainerID string
	// Runtime is the container runtime prefix of the systemd scope name, empty with the cgroupfs driver.
	Runtime string
}

var (
	// systemd driver: kubepods.slice, kubepods-<qos>.slice, kubepods-<qos>-pod<uid>.slice. The cgroup root of
	// the kubelet can add a prefix such as kubelet-.
	slicePod = regexp.MustCompile(`^(?:.+-)?kubepods(?:-(?:burstable|besteffort))?-pod([0-9a-f_]+)\.slice$`)
	sliceTop = regexp.MustCompile(`^(?:.+-)?kubepods(?:-(?:burstable|besteffort))?\.slice$`)
	// cgroupfs driver: kubepods, <qos>, pod<uid>.
	fsPod = regexp.MustCompile(`^pod([0-9a-f-]+)$`)
	// scope of a container: <runtime>-<id>.scope with the systemd driver, <id> with cgroupfs and containerd.
	container = regexp.MustCompile(`^(?:(cri-containerd|crio|docker)-)?([0-9a-f]{64})(?:\.scope)?$`)
)

// ParsePath classifies a cgroup path relative to the cgroup root. Deeper segments than the container, such
// as the container cgroup that CRI-O nests inside its scope, belong to the container. The first pod UID wins,
// so that a container cannot rename its pod with a cgroup of its own.
func ParsePath(rel string) PathInfo {
	var info PathInfo
	for _, seg := range strings.Split(strings.Trim(rel, "/"), "/") {
		switch {
		case info.PodUID == "" && slicePod.MatchString(seg):
			info.Pod = true
			info.PodUID = strings.ReplaceAll(slicePod.FindStringSubmatch(seg)[1], "_", "-")
		case sliceTop.MatchString(seg), seg == "kubepods":
			info.Pod = true
		case info.Pod && info.PodUID == "" && (seg == "burstable" || seg == "besteffort"):
			// qos directory of the cgroupfs driver
		case info.Pod && info.PodUID == "" && fsPod.MatchString(seg):
			info.PodUID = fsPod.FindStringSubmatch(seg)[1]
		case info.PodUID != "" && info.ContainerID == "" && container.MatchString(seg):
			m := container.FindStringSubmatch(seg)
			info.Runtime, info.ContainerID = m[1], m[2]
		}
	}
	return info
}

// Protected reports whether a cgroup belongs to the Kubernetes hierarchy without being a container: the
// kubepods slices and the pod cgroups are never killed.
func Protected(rel string) bool {
	info := ParsePath(rel)
	return info.Pod && info.ContainerID == ""
}

// PodLevel reports whether a cgroup is the cgroup of one pod, above its containers.
func PodLevel(rel string) bool {
	info := ParsePath(rel)
	return info.PodUID != "" && info.ContainerID == ""
}

// ContainerLevel reports whether a cgroup is the cgroup of a container itself, not one nested below it.
func ContainerLevel(rel string) bool {
	return ParsePath(rel).ContainerID != "" && ParsePath(path.Dir(rel)).ContainerID == ""
}
