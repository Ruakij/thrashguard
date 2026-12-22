// SPDX-License-Identifier: GPL-3.0-or-later

package kube

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func podJSON(name, namespace, podUID, statuses string) string {
	return `{"metadata":{"name":"` + name + `","namespace":"` + namespace + `","uid":"` + podUID + `"},"status":{` + statuses + `}}`
}

func podList(items ...string) string { return `{"items":[` + strings.Join(items, ",") + `]}` }

func web1() string {
	return podJSON("web-1", "prod", uid, `"containerStatuses":[{"name":"app","containerID":"containerd://`+id1+`"}]`)
}

var scopePath = "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id1 + ".scope"

// api is a fake API server that records what it was asked.
type api struct {
	*httptest.Server
	mu     sync.Mutex
	lists  int
	events []map[string]any
	last   *http.Request
	// status and body answer pod lists, eventStatus answers event creations.
	status      int
	body        string
	eventStatus int
}

func newAPI(t *testing.T, body string) *api {
	t.Helper()
	a := &api{status: http.StatusOK, body: body, eventStatus: http.StatusCreated}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.last = r
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/pods":
			a.lists++
			w.WriteHeader(a.status)
			_, _ = io.WriteString(w, a.body)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events"):
			b, _ := io.ReadAll(r.Body)
			var ev map[string]any
			_ = json.Unmarshal(b, &ev)
			a.events = append(a.events, ev)
			w.WriteHeader(a.eventStatus)
			_, _ = io.WriteString(w, "{}")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *api) client() *Client {
	return &Client{Base: a.URL, Node: "node-a", Token: "tok", HTTP: a.Client(), Now: func() time.Time { return time.Unix(1_000_000, 0) }}
}

func TestResolveAndEvent(t *testing.T) {
	var gotAuth, gotSelector, gotVersion string
	var event map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/pods":
			gotSelector, gotVersion = r.URL.Query().Get("fieldSelector"), r.URL.Query().Get("resourceVersion")
			_, _ = io.WriteString(w, podList(web1()))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/prod/events":
			if ct := r.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &event)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "{}")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, Node: "node-a", Token: "tok", HTTP: srv.Client(), Now: func() time.Time { return time.Unix(1_000_000, 0) }}

	w, err := c.resolve(context.Background(), scopePath)
	if err != nil {
		t.Fatal(err)
	}
	if w != (Workload{Namespace: "prod", Pod: "web-1", PodUID: uid, Container: "app"}) {
		t.Fatalf("got %+v", w)
	}
	if gotAuth != "Bearer tok" || gotSelector != "spec.nodeName=node-a" || gotVersion != "0" {
		t.Fatalf("auth %q, fieldSelector %q, resourceVersion %q", gotAuth, gotSelector, gotVersion)
	}

	if err := c.Event(context.Background(), w, "killed it"); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"apiVersion": "v1", "kind": "Event", "reason": "ThrashKilled", "type": "Warning", "message": "killed it",
		"count": float64(1), "firstTimestamp": "1970-01-12T13:46:40Z", "lastTimestamp": "1970-01-12T13:46:40Z",
		"metadata":       map[string]any{"generateName": "web-1.", "namespace": "prod"},
		"involvedObject": map[string]any{"apiVersion": "v1", "kind": "Pod", "namespace": "prod", "name": "web-1", "uid": uid},
		"source":         map[string]any{"component": "thrashguard", "host": "node-a"},
	}
	got, _ := json.Marshal(event)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("event\n got %s\nwant %s", got, exp)
	}
}

// resolve names the pod behind one path from a fresh list.
func (c *Client) resolve(ctx context.Context, rel string) (Workload, error) {
	lookup, err := c.Pods(ctx)
	if err != nil {
		return Workload{}, err
	}
	return lookup(rel)
}

func TestEveryListAsksTheAPI(t *testing.T) {
	a := newAPI(t, podList(web1()))
	c := a.client()
	for i := 1; i <= 3; i++ {
		if _, err := c.Pods(context.Background()); err != nil || a.lists != i {
			t.Fatalf("lists = %d, err = %v", a.lists, err)
		}
	}
}

func TestResolveLevels(t *testing.T) {
	a := newAPI(t, podList(web1()))
	lookup, err := a.client().Pods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pod, err := lookup("/kubepods.slice/kubepods-pod" + us + ".slice")
	if err != nil || pod.Pod != "web-1" || pod.Container != "" || !pod.Known() {
		t.Fatalf("pod level: %+v %v", pod, err)
	}
	// A path outside Kubernetes and the kubepods cgroups above the pod have no UID.
	for _, rel := range []string{"/system.slice/x.service", "/kubepods.slice"} {
		if none, err := lookup(rel); err != nil || none.Known() {
			t.Fatalf("%s: %+v %v", rel, none, err)
		}
	}
	// A container that the pod status does not list gives the pod without a container.
	unknown := "/kubepods.slice/kubepods-pod" + us + ".slice/cri-containerd-" + id2 + ".scope"
	if w, err := lookup(unknown); err != nil || w.Pod != "web-1" || w.Container != "" {
		t.Fatalf("unknown container: %+v %v", w, err)
	}
	// One list answers every path.
	if a.lists != 1 {
		t.Fatalf("lists = %d", a.lists)
	}
}

func TestResolvePicksThePodByUID(t *testing.T) {
	other := "11111111-2222-4333-8444-555555555555"
	a := newAPI(t, podList(
		podJSON("other", "prod", other, `"containerStatuses":[{"name":"app","containerID":"containerd://`+id1+`"}]`),
		web1(),
	))
	w, err := a.client().resolve(context.Background(), scopePath)
	if err != nil || w.Pod != "web-1" {
		t.Fatalf("got %+v %v", w, err)
	}
}

// The cgroup of a static pod carries the config hash, the mirror pod in the API another UID.
func TestResolveFindsAStaticPod(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef"
	a := newAPI(t, podList(web1(), `{"metadata":{"name":"etcd-node-a","namespace":"kube-system","uid":"`+uid+
		`x","annotations":{"kubernetes.io/config.mirror":"`+hash+`"}}}`))
	w, err := a.client().resolve(context.Background(), "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod"+hash+".slice")
	if err != nil || w.Pod != "etcd-node-a" || w.PodUID != uid+"x" {
		t.Fatalf("got %+v, %v, want the mirror pod with its own UID", w, err)
	}
}

func TestAMirrorAnnotationDoesNotTakeOverAPod(t *testing.T) {
	claim := func(name, hash string) string {
		return `{"metadata":{"name":"` + name + `","namespace":"x","uid":"` + name +
			`","annotations":{"kubernetes.io/config.mirror":"` + hash + `"}}}`
	}
	t.Run("the pod with the UID wins", func(t *testing.T) {
		a := newAPI(t, podList(claim("other", uid), web1()))
		if w, err := a.client().resolve(context.Background(), scopePath); err != nil || w.Pod != "web-1" {
			t.Fatalf("got %+v %v", w, err)
		}
	})
	t.Run("two claims of one hash name no pod", func(t *testing.T) {
		const hash = "0123456789abcdef0123456789abcdef"
		a := newAPI(t, podList(claim("a", hash), claim("b", hash)))
		w, err := a.client().resolve(context.Background(), "/kubepods/pod"+hash)
		if err == nil || !strings.Contains(err.Error(), "claim to mirror") || w.Known() {
			t.Fatalf("got %+v %v", w, err)
		}
	})
}

func TestResolveFindsContainersOfEveryKind(t *testing.T) {
	statuses := `"initContainerStatuses":[{"name":"init","containerID":"containerd://` + id1 + `"}],
	  "ephemeralContainerStatuses":[{"name":"debug","containerID":"cri-o://` + id2 + `"}]`
	a := newAPI(t, podList(podJSON("web-1", "prod", uid, statuses)))
	for id, want := range map[string]string{id1: "init", id2: "debug"} {
		w, err := a.client().resolve(context.Background(), "/kubepods/pod"+uid+"/"+id)
		if err != nil || w.Container != want {
			t.Fatalf("%s: got %+v %v, want container %s", id, w, err, want)
		}
	}
}

func TestContainerName(t *testing.T) {
	var p podInfo
	if err := json.Unmarshal([]byte(`{"status":{"containerStatuses":[
		{"name":"restarted","containerID":"containerd://new","lastState":{"terminated":{"containerID":"containerd://`+id1+`"}}},
		{"name":"bare","containerID":"`+id2+`"},
		{"name":"waiting"}]}}`), &p); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		id1:      "restarted", // the killed container is found in the last state, the kubelet restarted it already
		id2:      "bare",      // a container ID without a runtime scheme
		"absent": "",
		"":       "",
	} {
		if got := containerName(&p, id); got != want {
			t.Errorf("containerName(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestResolveErrors(t *testing.T) {
	forbidden := `{"kind":"Status","status":"Failure","message":"pods is forbidden: User \"system:serviceaccount:thrashguard:thrashguard\" cannot list resource \"pods\"","reason":"Forbidden","code":403}`
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"RBAC denies the list", http.StatusForbidden, forbidden, "403 Forbidden"},
		{"the message of the denial is kept", http.StatusForbidden, forbidden, "cannot list resource"},
		{"unauthorized", http.StatusUnauthorized, "no", "401"},
		{"server error", http.StatusInternalServerError, "boom", "500"},
		{"unavailable", http.StatusServiceUnavailable, "", "503"},
		{"not json", http.StatusOK, "<html>", "invalid character"},
		{"truncated json", http.StatusOK, `{"items":[{"metadata"`, "unexpected end"},
		{"no pods", http.StatusOK, `{"items":[]}`, "is not on node node-a"},
		{"the pod runs elsewhere", http.StatusOK, podList(podJSON("x", "p", "11111111-2222-4333-8444-555555555555", "")), "is not on node"},
		{"null body", http.StatusOK, "null", "is not on node"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAPI(t, tt.body)
			a.status = tt.status
			_, err := a.client().resolve(context.Background(), scopePath)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want an error with %q", err, tt.wantErr)
			}
		})
	}
}

func TestErrorBodiesAreTruncated(t *testing.T) {
	a := newAPI(t, strings.Repeat("x", 5000))
	a.status = http.StatusBadGateway
	_, err := a.client().resolve(context.Background(), scopePath)
	if err == nil || len(err.Error()) > 400 {
		t.Fatalf("an error must not carry a whole body: %v", err)
	}
}

func TestEventErrors(t *testing.T) {
	a := newAPI(t, podList(web1()))
	c := a.client()
	if err := c.Event(context.Background(), Workload{}, "x"); err == nil {
		t.Fatal("an event without a pod must fail")
	}
	a.eventStatus = http.StatusForbidden
	err := c.Event(context.Background(), Workload{Namespace: "prod", Pod: "web-1", PodUID: uid}, "x")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("RBAC without events/create must fail: %v", err)
	}
	if len(a.events) != 1 {
		t.Fatalf("events posted = %d", len(a.events))
	}
}

func TestEventEscapesTheNamespace(t *testing.T) {
	a := newAPI(t, "")
	err := a.client().Event(context.Background(), Workload{Namespace: "a/b c", Pod: "p", PodUID: uid}, "m")
	if err != nil {
		t.Fatal(err)
	}
	if got := a.last.URL.EscapedPath(); got != "/api/v1/namespaces/a%2Fb%20c/events" {
		t.Fatalf("path = %s", got)
	}
}

func TestRequestsWithoutAToken(t *testing.T) {
	a := newAPI(t, podList(web1()))
	c := a.client()
	c.Token = ""
	if _, err := c.resolve(context.Background(), scopePath); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.last.Header["Authorization"]; ok {
		t.Fatal("an Authorization header was sent without a token")
	}
}

// The kubelet rotates the token of a pod, so the file is read for every request.
func TestTokenFileIsReadForEveryRequest(t *testing.T) {
	a := newAPI(t, podList(web1()))
	c := a.client()
	c.Token = "ignored"
	c.TokenFile = filepath.Join(t.TempDir(), "token")
	for _, tok := range []string{"first\n", "second"} {
		if err := os.WriteFile(c.TokenFile, []byte(tok), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.resolve(context.Background(), scopePath); err != nil {
			t.Fatal(err)
		}
		if got, want := a.last.Header.Get("Authorization"), "Bearer "+strings.TrimSpace(tok); got != want {
			t.Fatalf("Authorization = %q, want %q", got, want)
		}
	}
	if err := os.Remove(c.TokenFile); err != nil {
		t.Fatal(err)
	}
	before := a.lists
	if _, err := c.resolve(context.Background(), scopePath); err == nil || a.lists != before {
		t.Fatalf("a missing token file must fail before any request: %v", err)
	}
}

func TestUnreachableServerAndCanceledContext(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	c := &Client{Base: "http://" + addr, Node: "n", HTTP: &http.Client{Timeout: time.Second}}
	if _, err := c.resolve(context.Background(), scopePath); err == nil {
		t.Fatal("a closed port must fail")
	}
	if err := c.Event(context.Background(), Workload{Namespace: "p", Pod: "p"}, "m"); err == nil {
		t.Fatal("a closed port must fail for events")
	}

	a := newAPI(t, podList(web1()))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.client().resolve(ctx, scopePath); err == nil {
		t.Fatal("a canceled context must fail")
	}
	if _, err := (&Client{Base: "://bad", Node: "n", HTTP: http.DefaultClient}).resolve(context.Background(), scopePath); err == nil {
		t.Fatal("a broken base URL must fail")
	}
}

func TestSlowServerRunsIntoTheClientTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	c := &Client{Base: srv.URL, Node: "n", HTTP: &http.Client{Timeout: 50 * time.Millisecond}}
	start := time.Now()
	if _, err := c.resolve(context.Background(), scopePath); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("a hanging API server must time out: %v", err)
	}
}

func TestNowDefaultsToTheClock(t *testing.T) {
	a := newAPI(t, "")
	c := a.client()
	c.Now = nil
	if err := c.Event(context.Background(), Workload{Namespace: "p", Pod: "p", PodUID: uid}, "m"); err != nil {
		t.Fatal(err)
	}
	ts, ok := a.events[0]["firstTimestamp"].(string)
	if !ok {
		t.Fatal("no timestamp")
	}
	if got, err := time.Parse(time.RFC3339, ts); err != nil || time.Since(got) > time.Minute {
		t.Fatalf("timestamp %q is not now: %v", ts, err)
	}
}

func TestWorkloadKnown(t *testing.T) {
	if (Workload{}).Known() || !(Workload{Pod: "p"}).Known() {
		t.Fatal("Known follows the pod name")
	}
}

// serviceAccount writes a service account directory with the certificate of the TLS test server.
func serviceAccount(t *testing.T, srv *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	old := serviceAccountDir
	serviceAccountDir = dir
	t.Cleanup(func() { serviceAccountDir = old })
	if srv != nil {
		ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		if err := os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInCluster(t *testing.T) {
	var gotAuth string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, podList(web1()))
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	serviceAccount(t, srv)
	u, _ := url.Parse(srv.URL)
	t.Setenv("KUBERNETES_SERVICE_HOST", u.Hostname())
	t.Setenv("KUBERNETES_SERVICE_PORT", u.Port())

	c, err := InCluster("node-a")
	if err != nil {
		t.Fatal(err)
	}
	if c.Node != "node-a" || c.Base != srv.URL {
		t.Fatalf("got %+v", c)
	}
	w, err := c.resolve(context.Background(), scopePath)
	if err != nil || w.Pod != "web-1" || gotAuth != "Bearer sa-token" {
		t.Fatalf("got %+v %v with auth %q: the CA and the token file of the service account must be used", w, err, gotAuth)
	}
	// A server with another certificate is not trusted.
	other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, podList(web1())) }))
	other.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}, MinVersion: tls.VersionTLS12}
	other.StartTLS()
	defer other.Close()
	c.Base = other.URL
	if _, err := c.resolve(context.Background(), scopePath); err == nil {
		t.Fatal("a certificate that is not in ca.crt was trusted")
	}
}

// selfSigned returns a certificate for 127.0.0.1 that differs from the one of httptest, which all of its
// servers share.
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestInClusterFailures(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()

	t.Run("no service host", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "443")
		if _, err := InCluster("n"); err == nil || !strings.Contains(err.Error(), "KUBERNETES_SERVICE_HOST") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no service port", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		if _, err := InCluster("n"); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("no node name", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
		t.Setenv("KUBERNETES_SERVICE_PORT", "443")
		if _, err := InCluster(""); err == nil || !strings.Contains(err.Error(), "NODE_NAME") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("ca.crt missing", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
		t.Setenv("KUBERNETES_SERVICE_PORT", "443")
		serviceAccount(t, nil)
		if _, err := InCluster("n"); err == nil || !os.IsNotExist(unwrapPath(err)) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("ca.crt without a certificate", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
		t.Setenv("KUBERNETES_SERVICE_PORT", "443")
		serviceAccount(t, nil)
		if err := os.WriteFile(filepath.Join(serviceAccountDir, "ca.crt"), []byte("not pem"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := InCluster("n"); err == nil || !strings.Contains(err.Error(), "no certificate") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("token missing fails at the first request", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
		t.Setenv("KUBERNETES_SERVICE_PORT", "443")
		serviceAccount(t, srv)
		c, err := InCluster("n")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(serviceAccountDir, "token")); err != nil {
			t.Fatal(err)
		}
		if _, err := c.resolve(context.Background(), scopePath); err == nil || !os.IsNotExist(unwrapPath(err)) {
			t.Fatalf("got %v", err)
		}
	})
}

func unwrapPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe
	}
	return err
}
