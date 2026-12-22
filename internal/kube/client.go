// SPDX-License-Identifier: GPL-3.0-or-later

package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// serviceAccountDir is a variable so that tests can point it at a temporary directory.
var serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// Workload names the pod and container a cgroup belongs to. Container is empty for a pod level cgroup.
type Workload struct {
	Namespace string
	Pod       string
	PodUID    string
	Container string
}

// Known reports whether the pod is set.
func (w Workload) Known() bool { return w.Pod != "" }

// Client talks to the API server about the pods of one node.
type Client struct {
	// Base is the URL of the API server without a trailing slash.
	Base string
	Node string
	// Token is the bearer token, used when TokenFile is empty.
	Token string
	// TokenFile is read on every request, as the kubelet rotates the token of a pod.
	TokenFile string
	HTTP      *http.Client
	// Now is replaceable for tests.
	Now func() time.Time
}

type podInfo struct {
	Metadata struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		UID         string            `json:"uid"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Status struct {
		InitContainerStatuses      []containerStatus `json:"initContainerStatuses"`
		ContainerStatuses          []containerStatus `json:"containerStatuses"`
		EphemeralContainerStatuses []containerStatus `json:"ephemeralContainerStatuses"`
	} `json:"status"`
}

type containerStatus struct {
	Name        string `json:"name"`
	ContainerID string `json:"containerID"`
	LastState   struct {
		Terminated *struct {
			ContainerID string `json:"containerID"`
		} `json:"terminated"`
	} `json:"lastState"`
}

// InCluster builds a client from the service account of the pod, for the node in nodeName.
func InCluster(nodeName string) (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are not set")
	}
	if nodeName == "" {
		return nil, errors.New("NODE_NAME is not set")
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificate in the service account ca.crt")
	}
	return &Client{
		Base:      "https://" + net.JoinHostPort(host, port),
		Node:      nodeName,
		TokenFile: serviceAccountDir + "/token",
		HTTP: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// do sends a request and returns the body of a 2xx answer.
func (c *Client) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	token := c.Token
	if c.TokenFile != "" {
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(b))
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s %s: %s: %.200s", method, path, resp.Status, data)
	}
	return data, nil
}

// mirrorAnnotation is set on the mirror pod of a static pod. It holds the UID the kubelet runs the pod under,
// which names its cgroup, while the mirror pod in the API has a UID of its own.
const mirrorAnnotation = "kubernetes.io/config.mirror"

// list returns the pods of the node.
func (c *Client) list(ctx context.Context) ([]*podInfo, error) {
	// resourceVersion=0 lets the API server answer from its watch cache.
	q := url.Values{"fieldSelector": {"spec.nodeName=" + c.Node}, "resourceVersion": {"0"}}
	data, err := c.do(ctx, http.MethodGet, "/api/v1/pods?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []*podInfo `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// find returns the pod with the UID of a cgroup. A pod that has the UID itself comes before one that only claims
// it in its annotation, which whoever creates a pod can set. Several claims name no pod.
func (c *Client) find(pods []*podInfo, uid string) (*podInfo, error) {
	var mirrors []*podInfo
	for _, p := range pods {
		if p.Metadata.UID == uid {
			return p, nil
		}
		if p.Metadata.Annotations[mirrorAnnotation] == uid {
			mirrors = append(mirrors, p)
		}
	}
	switch len(mirrors) {
	case 0:
		return nil, fmt.Errorf("pod %s is not on node %s", uid, c.Node)
	case 1:
		return mirrors[0], nil
	}
	return nil, fmt.Errorf("%d pods on node %s claim to mirror the static pod %s", len(mirrors), c.Node, uid)
}

// Lookup maps a cgroup path to its pod and container. A path outside the Kubernetes hierarchy gives an unknown
// workload and no error. The container is empty when the path is at pod level or the container is not in the
// status of the pod.
type Lookup func(rel string) (Workload, error)

// Pods lists the pods of the node once and returns the Lookup in that list.
func (c *Client) Pods(ctx context.Context) (Lookup, error) {
	pods, err := c.list(ctx)
	if err != nil {
		return nil, err
	}
	return func(rel string) (Workload, error) {
		info := ParsePath(rel)
		if info.PodUID == "" {
			return Workload{}, nil
		}
		p, err := c.find(pods, info.PodUID)
		if err != nil {
			return Workload{}, err
		}
		w := Workload{Namespace: p.Metadata.Namespace, Pod: p.Metadata.Name, PodUID: p.Metadata.UID}
		if info.ContainerID != "" {
			w.Container = containerName(p, info.ContainerID)
		}
		return w, nil
	}, nil
}

// containerName finds the container with the ID, in the current or the last terminated state, since the
// kubelet starts a killed container again right away.
func containerName(p *podInfo, id string) string {
	if id == "" {
		return ""
	}
	for _, list := range [][]containerStatus{p.Status.ContainerStatuses, p.Status.InitContainerStatuses, p.Status.EphemeralContainerStatuses} {
		for _, cs := range list {
			if strings.HasSuffix(cs.ContainerID, "://"+id) || cs.ContainerID == id {
				return cs.Name
			}
			if t := cs.LastState.Terminated; t != nil && (strings.HasSuffix(t.ContainerID, "://"+id) || t.ContainerID == id) {
				return cs.Name
			}
		}
	}
	return ""
}

// Event creates a Warning event with reason ThrashKilled on the pod.
func (c *Client) Event(ctx context.Context, w Workload, message string) error {
	if !w.Known() {
		return errors.New("no pod to report on")
	}
	now := c.now().UTC().Format(time.RFC3339)
	ev := map[string]any{
		"apiVersion": "v1",
		"kind":       "Event",
		"metadata":   map[string]any{"generateName": w.Pod + ".", "namespace": w.Namespace},
		"involvedObject": map[string]any{
			"apiVersion": "v1", "kind": "Pod", "namespace": w.Namespace, "name": w.Pod, "uid": w.PodUID,
		},
		"reason":         "ThrashKilled",
		"type":           "Warning",
		"message":        message,
		"count":          1,
		"firstTimestamp": now,
		"lastTimestamp":  now,
		"source":         map[string]any{"component": "thrashguard", "host": c.Node},
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, "/api/v1/namespaces/"+url.PathEscape(w.Namespace)+"/events", body)
	return err
}
