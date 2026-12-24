package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
const maxPodListBytes = 16 << 20

type podInfo struct {
	Namespace string
	Name      string
	App       string
}

// podCache keeps the list of Running Pods scheduled on this node, keyed by Pod UID.
// It talks to the API server directly with the in-cluster ServiceAccount
// instead of pulling in client-go.
type podCache struct {
	nodeName  string
	selector  string
	apiURL    string
	client    *http.Client
	tokenFile string

	mu          sync.RWMutex
	pods        map[string]podInfo
	lastSuccess time.Time
}

func newPodCache(nodeName, selector string) (*podCache, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if "" == host || "" == port {
		return nil, fmt.Errorf("not running in a Kubernetes cluster: KUBERNETES_SERVICE_HOST/PORT not set")
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("failed to read ServiceAccount CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("failed to parse ServiceAccount CA")
	}

	return &podCache{
		nodeName:  nodeName,
		selector:  selector,
		apiURL:    "https://" + net.JoinHostPort(host, port),
		tokenFile: serviceAccountDir + "/token",
		client: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
		},
		pods: map[string]podInfo{},
	}, nil
}

func (c *podCache) run(interval time.Duration) {
	for {
		pods, err := c.list()
		if err != nil {
			// keep serving the last known list
			log.Println("Failed to list pods:", err)
		} else {
			c.mu.Lock()
			c.pods = pods
			c.lastSuccess = time.Now()
			c.mu.Unlock()
		}
		time.Sleep(interval)
	}
}

func (c *podCache) snapshot() (map[string]podInfo, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastSuccess.IsZero() || time.Since(c.lastSuccess) > 2*time.Minute {
		return nil, fmt.Errorf("Pod cache has no recent successful API refresh")
	}
	pods := make(map[string]podInfo, len(c.pods))
	for uid, p := range c.pods {
		pods[uid] = p
	}
	return pods, nil
}

type podList struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []struct {
		Metadata struct {
			UID       string            `json:"uid"`
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			HostNetwork bool `json:"hostNetwork"`
		} `json:"spec"`
	} `json:"items"`
}

func (c *podCache) list() (map[string]podInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("limit", "500")
	q.Set("fieldSelector", "spec.nodeName="+c.nodeName+",status.phase=Running")
	if "" != c.selector {
		q.Set("labelSelector", c.selector)
	}
	// re-read every time: projected ServiceAccount tokens are rotated by kubelet
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read ServiceAccount token: %w", err)
	}
	pods := make(map[string]podInfo)
	remaining := int64(maxPodListBytes)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+"/api/v1/pods?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		resp, err := c.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("list pods: %s", resp.Status)
		}
		list, n, err := decodePodList(resp.Body, remaining)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		remaining -= n
		for _, item := range list.Items {
			// hostNetwork Pods share the node's network namespace, counting them
			// would report the whole node's connections once per such Pod.
			if item.Spec.HostNetwork {
				continue
			}
			pods[item.Metadata.UID] = podInfo{
				Namespace: item.Metadata.Namespace,
				Name:      item.Metadata.Name,
				App:       appLabel(item.Metadata.Labels),
			}
		}
		if list.Metadata.Continue == "" {
			return pods, nil
		}
		q.Set("continue", list.Metadata.Continue)
	}
}

func decodePodList(r io.Reader, limit int64) (podList, int64, error) {
	var list podList
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return list, 0, fmt.Errorf("read pod list: %w", err)
	}
	if int64(len(data)) > limit {
		return list, 0, fmt.Errorf("Pod list exceeds response budget")
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return list, 0, fmt.Errorf("decode pod list: %w", err)
	}
	return list, int64(len(data)), nil
}

func appLabel(labels map[string]string) string {
	for _, k := range []string{"app.kubernetes.io/name", "app", "app.kubernetes.io/instance"} {
		if v := labels[k]; "" != v {
			return v
		}
	}
	return ""
}
