// SPDX-License-Identifier: GPL-3.0-or-later

package kube

import (
	"strings"
	"testing"
)

const (
	id1 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	id2 = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	uid = "6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	us  = "6f1b2c3d_4e5f_4a6b_8c7d_9e0f1a2b3c4d"
)

func TestParsePath(t *testing.T) {
	tests := []struct {
		name string
		rel  string
		want PathInfo
	}{
		{"systemd containerd burstable", "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + us + ".slice/cri-containerd-" + id1 + ".scope",
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1, Runtime: "cri-containerd"}},
		{"systemd crio besteffort", "/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod" + us + ".slice/crio-" + id1 + ".scope",
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1, Runtime: "crio"}},
		{"systemd docker guaranteed", "/kubepods.slice/kubepods-pod" + us + ".slice/docker-" + id1 + ".scope",
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1, Runtime: "docker"}},
		{"crio nested container cgroup", "/kubepods.slice/kubepods-pod" + us + ".slice/crio-" + id1 + ".scope/container",
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1, Runtime: "crio"}},
		{"systemd pod level", "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + us + ".slice",
			PathInfo{Pod: true, PodUID: uid}},
		{"systemd qos level", "/kubepods.slice/kubepods-burstable.slice", PathInfo{Pod: true}},
		{"systemd kubepods", "/kubepods.slice", PathInfo{Pod: true}},
		{"systemd with a cgroup root prefix", "/kubelet.slice/kubelet-kubepods.slice/kubelet-kubepods-burstable.slice/kubelet-kubepods-burstable-pod" + us + ".slice/cri-containerd-" + id1 + ".scope",
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1, Runtime: "cri-containerd"}},
		{"crio conmon is no container", "/kubepods.slice/kubepods-pod" + us + ".slice/crio-conmon-" + id1 + ".scope",
			PathInfo{Pod: true, PodUID: uid}},
		{"cgroupfs burstable", "/kubepods/burstable/pod" + uid + "/" + id1,
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1}},
		{"cgroupfs guaranteed", "/kubepods/pod" + uid + "/" + id1,
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1}},
		{"cgroupfs crio", "/kubepods/besteffort/pod" + uid + "/crio-" + id1,
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1, Runtime: "crio"}},
		{"cgroupfs pod level", "/kubepods/burstable/pod" + uid, PathInfo{Pod: true, PodUID: uid}},
		{"cgroupfs qos level", "/kubepods/burstable", PathInfo{Pod: true}},
		{"system service", "/system.slice/ssh.service", PathInfo{}},
		{"a burstable directory elsewhere", "/system.slice/burstable", PathInfo{}},
		{"root", "/", PathInfo{}},
		{"empty", "", PathInfo{}},
		{"only slashes", "///", PathInfo{}},
		{"no leading slash", "kubepods.slice/kubepods-pod" + us + ".slice", PathInfo{Pod: true, PodUID: uid}},
		{"trailing slash", "/kubepods.slice/kubepods-pod" + us + ".slice/", PathInfo{Pod: true, PodUID: uid}},
		{"upper case id is no container", "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + strings.ToUpper(id1) + ".scope",
			PathInfo{Pod: true, PodUID: uid}},
		{"id one digit short", "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id1[1:] + ".scope",
			PathInfo{Pod: true, PodUID: uid}},
		{"id one digit long", "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id1 + "0.scope",
			PathInfo{Pod: true, PodUID: uid}},
		{"unknown runtime", "/kubepods.slice/kubepods-pod" + us + ".slice/containerd-" + id1 + ".scope",
			PathInfo{Pod: true, PodUID: uid}},
		{"a slice that is not a pod", "/kubepods.slice/kubepods-pod" + us + "x.slice", PathInfo{Pod: true}},
		{"pod uid with upper case", "/kubepods/pod" + strings.ToUpper(uid), PathInfo{Pod: true}},
		{"container below no pod", "/system.slice/cri-containerd-" + id1 + ".scope", PathInfo{}},
		{"a pod slice inside a container does not rename the pod", "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id1 + ".scope/kubepods-podabc.slice",
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1, Runtime: "cri-containerd"}},
		{"nor inside a cgroupfs container", "/kubepods/pod" + uid + "/" + id1 + "/kubepods-podabc.slice",
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1}},
		{"the first container wins", "/kubepods/pod" + uid + "/" + id1 + "/" + id2,
			PathInfo{Pod: true, PodUID: uid, ContainerID: id1}},
		{"qos name below the pod is no qos", "/kubepods/pod" + uid + "/burstable", PathInfo{Pod: true, PodUID: uid}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParsePath(tt.rel); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestContainerLevel(t *testing.T) {
	scope := "/kubepods.slice/kubepods-pod" + us + ".slice/crio-" + id1 + ".scope"
	for rel, want := range map[string]bool{
		scope:                             true,
		"/kubepods/pod" + uid + "/" + id1: true,
		scope + "/container":              false,
		scope + "/system.slice":           false,
		"/kubepods.slice/kubepods-pod" + us + ".slice": false,
		"/system.slice/docker-" + id1 + ".scope":       false,
		"/":                                            false,
	} {
		if got := ContainerLevel(rel); got != want {
			t.Errorf("ContainerLevel(%q) = %v", rel, got)
		}
	}
}

func TestProtectedAndPodLevel(t *testing.T) {
	scope := "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id1 + ".scope"
	tests := []struct {
		rel       string
		protected bool
		podLevel  bool
	}{
		{"/kubepods.slice", true, false},
		{"/kubepods.slice/kubepods-burstable.slice", true, false},
		{"/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + us + ".slice", true, true},
		{"/kubepods/burstable/pod" + uid, true, true},
		{"/kubepods/burstable", true, false},
		{scope, false, false},
		{scope + "/container", false, false},
		{"/kubepods/pod" + uid + "/" + id1, false, false},
		{"/system.slice/foo.service", false, false},
		{"/", false, false},
		{"", false, false},
	}
	for _, tt := range tests {
		if got := Protected(tt.rel); got != tt.protected {
			t.Errorf("Protected(%q) = %v", tt.rel, got)
		}
		if got := PodLevel(tt.rel); got != tt.podLevel {
			t.Errorf("PodLevel(%q) = %v", tt.rel, got)
		}
	}
}
