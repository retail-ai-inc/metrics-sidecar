package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPodListPaginationAndFiltering(t *testing.T) {
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing authorization")
		}
		q := r.URL.Query()
		if q.Get("fieldSelector") != "spec.nodeName=node-a,status.phase=Running" || q.Get("labelSelector") != "app=test" || q.Get("limit") != "500" {
			t.Errorf("unexpected selectors: %v", q)
		}
		switch q.Get("continue") {
		case "":
			fmt.Fprint(w, `{"metadata":{"continue":"next"},"items":[{"metadata":{"uid":"a","name":"pod-a","namespace":"test","labels":{"app":"test"}}}]}`)
		case "next":
			fmt.Fprint(w, `{"items":[{"metadata":{"uid":"b","name":"host-pod"},"spec":{"hostNetwork":true}},{"metadata":{"uid":"c","name":"pod-c","namespace":"test"}}]}`)
		default:
			t.Error("unexpected continuation")
		}
	}))
	defer s.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, "test-token\n")
	c := &podCache{nodeName: "node-a", selector: "app=test", apiURL: s.URL, client: s.Client(), tokenFile: tokenFile}
	pods, err := c.list()
	if err != nil || len(pods) != 2 || pods["a"].App != "test" || pods["c"].Name != "pod-c" || requests != 2 {
		t.Fatalf("pods=%v requests=%d error=%v", pods, requests, err)
	}
}

func TestPodListResponseBudget(t *testing.T) {
	if _, _, err := decodePodList(strings.NewReader(`{"items":[]}`), 5); err == nil {
		t.Fatal("oversized API response accepted")
	}
	if _, _, err := decodePodList(strings.NewReader(`{"items":[]} trailing`), 100); err == nil {
		t.Fatal("trailing data accepted")
	}
}

func TestPodCacheServesKnownPodsWithVisibleStaleness(t *testing.T) {
	c := &podCache{pods: map[string]podInfo{"a": {Name: "a"}}}
	if _, err := c.snapshot(); err == nil {
		t.Fatal("uninitialized cache accepted")
	}
	c.lastSuccess = time.Now().Add(-3 * time.Minute)
	snapshot, err := c.snapshot()
	if err != nil || snapshot.pods["a"].Name != "a" {
		t.Fatalf("known Pods lost during API outage: %v", err)
	}
	if !strings.Contains(snapshot.discoveryMetrics(time.Now()), "port_collector_pod_cache_stale 1\n") {
		t.Fatal("stale discovery not exposed")
	}
	c.lastSuccess = time.Now()
	snapshot, err = c.snapshot()
	if err != nil || snapshot.pods["a"].Name != "a" {
		t.Fatalf("fresh snapshot: %v %v", snapshot.pods, err)
	}
	if !strings.Contains(snapshot.discoveryMetrics(time.Now()), "port_collector_pod_cache_stale 0\n") {
		t.Fatal("fresh discovery marked stale")
	}
	delete(snapshot.pods, "a")
	if len(c.pods) != 1 {
		t.Fatal("snapshot mutated the cache")
	}
}
