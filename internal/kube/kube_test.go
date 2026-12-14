// SPDX-License-Identifier: GPL-3.0-or-later

package kube

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	id1 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParsePath(tt.rel); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestProtected(t *testing.T) {
	protected := []string{
		"/kubepods.slice",
		"/kubepods.slice/kubepods-burstable.slice",
		"/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + us + ".slice",
		"/kubepods/burstable/pod" + uid,
	}
	for _, p := range protected {
		if !Protected(p) {
			t.Errorf("%s must be protected", p)
		}
	}
	free := []string{
		"/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id1 + ".scope",
		"/system.slice/foo.service",
	}
	for _, p := range free {
		if Protected(p) {
			t.Errorf("%s must not be protected", p)
		}
	}
}

func podList() string {
	return `{"items":[{"metadata":{"name":"web-1","namespace":"prod","uid":"` + uid + `"},
	"status":{"containerStatuses":[{"name":"app","containerID":"containerd://` + id1 + `"}]}}]}`
}

func TestResolveAndEvent(t *testing.T) {
	var lists int
	var event map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/pods":
			lists++
			if got := r.URL.Query().Get("fieldSelector"); got != "spec.nodeName=node-a" {
				t.Errorf("fieldSelector = %q", got)
			}
			_, _ = io.WriteString(w, podList())
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/prod/events":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &event)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "{}")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Unix(1_000_000, 0)
	c := &Client{Base: srv.URL, Node: "node-a", Token: "tok", HTTP: srv.Client(), Now: func() time.Time { return now }}
	rel := "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id1 + ".scope"

	w, err := c.Resolve(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	if w != (Workload{Namespace: "prod", Pod: "web-1", PodUID: uid, Container: "app"}) {
		t.Fatalf("got %+v", w)
	}
	// Every lookup asks the API server, nothing is kept between decisions.
	if _, err := c.Resolve(context.Background(), rel); err != nil || lists != 2 {
		t.Fatalf("lists = %d, err = %v", lists, err)
	}

	pod, err := c.Resolve(context.Background(), "/kubepods.slice/kubepods-pod"+us+".slice")
	if err != nil || pod.Pod != "web-1" || pod.Container != "" {
		t.Fatalf("pod level: %+v %v", pod, err)
	}
	if none, err := c.Resolve(context.Background(), "/system.slice/x.service"); err != nil || none.Known() {
		t.Fatalf("non-pod path: %+v %v", none, err)
	}

	if err := c.Event(context.Background(), w, "killed it"); err != nil {
		t.Fatal(err)
	}
	if event["reason"] != "ThrashKilled" || event["type"] != "Warning" || event["message"] != "killed it" {
		t.Fatalf("event = %v", event)
	}
	if obj := event["involvedObject"].(map[string]any); obj["name"] != "web-1" || obj["uid"] != uid || obj["kind"] != "Pod" {
		t.Fatalf("involvedObject = %v", obj)
	}
}

func TestResolveErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, Node: "n", HTTP: srv.Client()}
	_, err := c.Resolve(context.Background(), "/kubepods.slice/kubepods-pod"+us+".slice")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v", err)
	}
	if err := c.Event(context.Background(), Workload{}, "x"); err == nil {
		t.Fatal("an event without a pod must fail")
	}
}

func TestContainerNameFindsTheKilledContainerInTheLastState(t *testing.T) {
	var p podInfo
	_ = json.Unmarshal([]byte(`{"status":{"containerStatuses":[{"name":"app","containerID":"containerd://new",
		"lastState":{"terminated":{"containerID":"containerd://`+id1+`"}}}]}}`), &p)
	if got := containerName(&p, id1); got != "app" {
		t.Fatalf("got %q", got)
	}
}
