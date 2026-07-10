package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	values := map[string]string{
		"SAVER_ADDRESS":          "127.0.0.1:18080",
		"SAVER_MAX_DOWNLOADS":    "4",
		"SAVER_DOWNLOAD_TIMEOUT": "2h",
		"SAVER_SHUTDOWN_TIMEOUT": "45s",
	}
	got, err := loadConfig(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	if got.Address != values["SAVER_ADDRESS"] || got.MaxDownloads != 4 ||
		got.DownloadTimeout != 2*time.Hour || got.ShutdownTimeout != 45*time.Second {
		t.Fatalf("unexpected configuration: %#v", got)
	}
}

func TestLoadConfigDefaultsToLoopback(t *testing.T) {
	got, err := loadConfig(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if got.Address != "127.0.0.1:8080" || got.MaxDownloads != defaultMaxDownloads ||
		got.DownloadTimeout != defaultDownloadTimeout || got.ShutdownTimeout != defaultShutdownTimeout {
		t.Fatalf("unexpected defaults: %#v", got)
	}
}

func TestLoadConfigRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{key: "SAVER_ADDRESS", value: "localhost"},
		{key: "SAVER_ADDRESS", value: ":0"},
		{key: "SAVER_ADDRESS", value: "192.0.2.10:8080"},
		{key: "SAVER_ADDRESS", value: "example.com:8080"},
		{key: "SAVER_MAX_DOWNLOADS", value: "0"},
		{key: "SAVER_MAX_DOWNLOADS", value: "many"},
		{key: "SAVER_DOWNLOAD_TIMEOUT", value: "0s"},
		{key: "SAVER_DOWNLOAD_TIMEOUT", value: "later"},
		{key: "SAVER_SHUTDOWN_TIMEOUT", value: "-1s"},
	}
	for _, test := range tests {
		t.Run(test.key+"="+test.value, func(t *testing.T) {
			if _, err := loadConfig(func(key string) string {
				if key == test.key {
					return test.value
				}
				return ""
			}); err == nil {
				t.Fatal("invalid configuration unexpectedly succeeded")
			}
		})
	}
}

func TestHealthcheckURL(t *testing.T) {
	tests := map[string]string{
		":8080":          "http://127.0.0.1:8080/api/v1/health",
		"0.0.0.0:9090":   "http://127.0.0.1:9090/api/v1/health",
		"[::]:8081":      "http://127.0.0.1:8081/api/v1/health",
		"[::1]:8082":     "http://[::1]:8082/api/v1/health",
		"localhost:8083": "http://localhost:8083/api/v1/health",
	}
	for address, want := range tests {
		t.Run(address, func(t *testing.T) {
			got, err := healthcheckURL(address)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("healthcheckURL(%q) = %q, want %q", address, got, want)
			}
		})
	}
}

func TestHealthcheckUsesConfiguredAddress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	if err := healthcheck(server.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
}

func TestServeStopsAfterContextCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, server, listener, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not shut down after cancellation")
	}
}

func TestServeWaitsForActiveRequestDuringGracefulShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() { done <- serve(ctx, server, listener, time.Second, logger) }()
	responseDone := make(chan error, 1)
	go func() {
		response, err := http.Get("http://" + listener.Addr().String())
		if err == nil {
			response.Body.Close()
		}
		responseDone <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request did not reach handler")
	}
	cancel()
	select {
	case err := <-done:
		t.Fatalf("server stopped before active request completed: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if err := <-responseDone; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
