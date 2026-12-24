package main

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetricsAccessControlAndCache(t *testing.T) {
	var calls atomic.Int32
	h := newMetricsHandler(func(context.Context) (string, error) {
		calls.Add(1)
		return "metric 1\n", nil
	}, "test-token", time.Minute, time.Second)
	for _, tc := range []struct {
		method, auth string
		status       int
	}{
		{"GET", "", 401},
		{"GET", "Bearer wrong-token", 401},
		{"POST", "Bearer test-token", 405},
		{"HEAD", "Bearer test-token", 200},
		{"GET", "Bearer test-token", 200},
		{"GET", "Bearer test-token", 200},
	} {
		r := httptest.NewRequest(tc.method, "/metrics", nil)
		r.Header.Set("Authorization", tc.auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s %q: status %d, want %d", tc.method, tc.auth, w.Code, tc.status)
		}
		if tc.method == "GET" && tc.status == 200 && w.Body.String() != "metric 1\n" {
			t.Fatalf("unexpected response %q", w.Body.String())
		}
		if tc.method == "HEAD" && w.Body.Len() != 0 {
			t.Fatal("HEAD must not return a body")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("collector called %d times, want 1", calls.Load())
	}
}

func TestMetricsCollectionConcurrencyLimit(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	h := newMetricsHandler(func(context.Context) (string, error) {
		calls.Add(1)
		close(started)
		<-release
		return "metric 1\n", nil
	}, "", time.Minute, time.Second)
	var first sync.WaitGroup
	first.Add(1)
	go func() {
		defer first.Done()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/metrics", nil))
	}()
	defer first.Wait()
	defer close(release)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("collector did not start")
	}
	var clients sync.WaitGroup
	for range 32 {
		clients.Add(1)
		go func() {
			defer clients.Done()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			if w.Code != 503 || w.Header().Get("Retry-After") == "" {
				t.Errorf("overlapping request: status %d, headers %v", w.Code, w.Header())
			}
		}()
	}
	clients.Wait()
	if calls.Load() != 1 {
		t.Fatalf("collector called %d times, want 1", calls.Load())
	}
}

func TestMetricsDeadlineAndFailureBackoff(t *testing.T) {
	var calls atomic.Int32
	h := newMetricsHandler(func(ctx context.Context) (string, error) {
		calls.Add(1)
		<-ctx.Done()
		return "sensitive partial output", ctx.Err()
	}, "", time.Minute, 10*time.Millisecond)
	for range 2 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if w.Code != 503 || strings.Contains(w.Body.String(), "sensitive") {
			t.Fatalf("unexpected failed collection response: %d %q", w.Code, w.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("failed collection retried %d times", calls.Load())
	}
}

func TestMetricsCancellation(t *testing.T) {
	started := make(chan struct{})
	done := make(chan struct{})
	h := newMetricsHandler(func(ctx context.Context) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	}, "", time.Minute, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer close(done)
		r := httptest.NewRequest("GET", "/metrics", nil).WithContext(ctx)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("collector did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("collection did not stop after cancellation")
	}
}

func TestServerRejectsSlowHeaders(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	s.Config = newMetricsServer("", s.Config.Handler)
	s.Config.ReadHeaderTimeout = 30 * time.Millisecond
	s.Start()
	defer s.Close()
	conn, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("GET /metrics HTTP/1.1\r\nHost: ")); err != nil {
		t.Fatal(err)
	}
	_, err = bufio.NewReader(conn).ReadString('\n')
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		t.Fatal("server did not close incomplete request headers")
	}
	if calls.Load() != 0 {
		t.Fatal("incomplete request reached the handler")
	}
}

func TestLoadServerConfig(t *testing.T) {
	for _, name := range []string{"METRICS_SIDECAR_PORT", "METRICS_LISTEN_ADDRESS", "METRICS_BEARER_TOKEN_FILE", "METRICS_TLS_CERT_FILE", "METRICS_TLS_KEY_FILE"} {
		t.Setenv(name, "")
	}
	t.Setenv("METRICS_LISTEN_ADDRESS", "::1")
	cfg, err := loadServerConfig()
	if err != nil || cfg.address != "[::1]:9999" {
		t.Fatalf("config: %+v %v", cfg, err)
	}
	t.Setenv("METRICS_SIDECAR_PORT", "70000")
	if _, err := loadServerConfig(); err == nil {
		t.Fatal("invalid port accepted")
	}
	t.Setenv("METRICS_SIDECAR_PORT", "9999")
	t.Setenv("METRICS_TLS_CERT_FILE", "certificate.pem")
	if _, err := loadServerConfig(); err == nil {
		t.Fatal("unpaired TLS certificate accepted")
	}
	t.Setenv("METRICS_TLS_KEY_FILE", "key.pem")
	path := filepath.Join(t.TempDir(), "token")
	t.Setenv("METRICS_BEARER_TOKEN_FILE", path)
	for _, token := range []string{"", "invalid token", strings.Repeat("a", 4097)} {
		if err := os.WriteFile(path, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadServerConfig(); err == nil {
			t.Fatal("invalid token accepted")
		}
	}
	if err := os.WriteFile(path, []byte("test-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadServerConfig()
	if err != nil || cfg.token != "test-token" {
		t.Fatalf("token config: %v", err)
	}
}
