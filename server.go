package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type metricsCollector func(context.Context) (string, error)

type serverConfig struct {
	address, token, certFile, keyFile string
}

func loadServerConfig() (serverConfig, error) {
	port := os.Getenv("METRICS_SIDECAR_PORT")
	if port == "" {
		port = "9999"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return serverConfig{}, fmt.Errorf("METRICS_SIDECAR_PORT must be between 1 and 65535")
	}
	host := os.Getenv("METRICS_LISTEN_ADDRESS")
	if host == "" {
		host = "0.0.0.0"
	}
	cfg := serverConfig{
		address:  net.JoinHostPort(host, port),
		certFile: os.Getenv("METRICS_TLS_CERT_FILE"),
		keyFile:  os.Getenv("METRICS_TLS_KEY_FILE"),
	}
	if (cfg.certFile == "") != (cfg.keyFile == "") {
		return serverConfig{}, fmt.Errorf("METRICS_TLS_CERT_FILE and METRICS_TLS_KEY_FILE must be set together")
	}
	if path := os.Getenv("METRICS_BEARER_TOKEN_FILE"); path != "" {
		f, err := os.Open(path)
		if err != nil {
			return serverConfig{}, fmt.Errorf("open metrics bearer token file: %w", err)
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		if err != nil {
			return serverConfig{}, fmt.Errorf("read metrics bearer token file: %w", err)
		}
		cfg.token = strings.TrimSpace(string(data))
		if len(data) > 4096 || cfg.token == "" || strings.ContainsAny(cfg.token, " \t\r\n") {
			return serverConfig{}, fmt.Errorf("metrics bearer token must be a nonempty token of at most 4096 bytes")
		}
	}
	return cfg, nil
}

func newMetricsServer(address string, handler http.Handler) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", handler)
	return &http.Server{
		Addr: address, Handler: mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

const maxCollectionWaiters = 32

type metricsResult struct {
	output string
	err    error
}

// Collection belongs to the exporter, not to the client which happened to
// request it first. It still has its own deadline and runs at most once.
func runMetricsCollection(collect metricsCollector, budget time.Duration) (result metricsResult) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			result = metricsResult{err: fmt.Errorf("metrics collection panicked: %v", recovered)}
		}
	}()
	result.output, result.err = collect(ctx)
	if result.err == nil {
		result.err = ctx.Err()
	}
	return result
}

// Cache successes and exporter failures. Concurrent cache misses share one
// collection, with a bounded number of waiters. No lock or collection slot is
// held while writing a response to a potentially slow client.
func newMetricsHandler(collect metricsCollector, token string, interval, budget time.Duration) http.Handler {
	type flight struct {
		done   chan struct{}
		result metricsResult
	}
	var mu sync.Mutex
	var lastAttempt time.Time
	var cached metricsResult
	var active *flight
	waiters := make(chan struct{}, maxCollectionWaiters)
	expected := sha256.Sum256([]byte("Bearer " + token))
	writeResult := func(w http.ResponseWriter, r *http.Request, result metricsResult) {
		if r.Context().Err() != nil {
			return
		}
		if result.err != nil {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "metrics collection failed", http.StatusServiceUnavailable)
		} else {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			io.WriteString(w, result.output)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if token != "" {
			actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Context().Err() != nil {
			return
		}
		// HEAD requests check access without starting expensive collection.
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			return
		}
		mu.Lock()
		if !lastAttempt.IsZero() && time.Since(lastAttempt) < interval {
			result := cached
			mu.Unlock()
			writeResult(w, r, result)
			return
		}
		if active != nil {
			pending := active
			select {
			case waiters <- struct{}{}:
				mu.Unlock()
			default:
				mu.Unlock()
				w.Header().Set("Retry-After", "5")
				http.Error(w, "too many collection waiters", http.StatusServiceUnavailable)
				return
			}
			select {
			case <-r.Context().Done():
				<-waiters
				return
			case <-pending.done:
				<-waiters
				writeResult(w, r, pending.result)
			}
			return
		}
		pending := &flight{done: make(chan struct{})}
		active = pending
		mu.Unlock()

		result := runMetricsCollection(collect, budget)
		mu.Lock()
		cached, lastAttempt = result, time.Now()
		pending.result = result
		active = nil
		close(pending.done)
		mu.Unlock()
		if result.err != nil {
			log.Printf("Metrics collection failed: %v", result.err)
		}
		writeResult(w, r, result)
	})
}
