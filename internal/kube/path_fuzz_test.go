// SPDX-License-Identifier: GPL-3.0-or-later

package kube

import (
	"regexp"
	"testing"
)

var (
	hex64   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	uidForm = regexp.MustCompile(`^[0-9a-f-]+$`)
)

// FuzzParsePath holds the invariants the guard relies on: a container ID is 64 lower case hex digits and
// needs a pod UID, a pod UID needs the kubepods hierarchy, and a pod level cgroup is protected.
func FuzzParsePath(f *testing.F) {
	f.Add("/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + us + ".slice/cri-containerd-" + id1 + ".scope")
	f.Add("/kubepods/burstable/pod" + uid + "/" + id1)
	f.Add("/kubepods.slice/kubepods-pod" + us + ".slice/crio-" + id1 + ".scope/container")
	f.Add("/system.slice/ssh.service")
	f.Add("")
	f.Add("kubepods/pod/pod-/")
	f.Fuzz(func(t *testing.T, rel string) {
		info := ParsePath(rel)
		if info.ContainerID != "" && !hex64.MatchString(info.ContainerID) {
			t.Fatalf("ParsePath(%q) container ID %q", rel, info.ContainerID)
		}
		if info.ContainerID != "" && info.PodUID == "" {
			t.Fatalf("ParsePath(%q) has a container without a pod: %+v", rel, info)
		}
		if info.PodUID != "" && (!info.Pod || !uidForm.MatchString(info.PodUID)) {
			t.Fatalf("ParsePath(%q) pod UID %q", rel, info.PodUID)
		}
		switch info.Runtime {
		case "":
		case "cri-containerd", "crio", "docker":
			if info.ContainerID == "" {
				t.Fatalf("ParsePath(%q) has a runtime without a container: %+v", rel, info)
			}
		default:
			t.Fatalf("ParsePath(%q) runtime %q", rel, info.Runtime)
		}
		if PodLevel(rel) && !Protected(rel) {
			t.Fatalf("%q is pod level but not protected", rel)
		}
		if Protected(rel) == (info.ContainerID != "") && info.Pod {
			t.Fatalf("Protected(%q) disagrees with the container ID: %+v", rel, info)
		}
		if !info.Pod && Protected(rel) {
			t.Fatalf("%q is protected outside the kubepods hierarchy", rel)
		}
	})
}
