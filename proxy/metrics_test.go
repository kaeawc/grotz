package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestForwardMetrics(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			t.Errorf("path = %q, want /metrics", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte("queued_time_s_count 3\n"))
	}))
	defer backend.Close()
	rec := httptest.NewRecorder()
	forwardMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil), strings.TrimPrefix(backend.URL, "http://"))
	response := rec.Result()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); got != "text/plain; version=0.0.4" {
		t.Errorf("content-type = %q", got)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "queued_time_s_count 3\n" {
		t.Errorf("body = %q, %v", body, err)
	}
}

func TestForwardMetricsOnlyGet(t *testing.T) {
	rec := httptest.NewRecorder()
	forwardMetrics(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil), "127.0.0.1:1")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}

func TestForwardMetricsUnavailable(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := strings.TrimPrefix(backend.URL, "http://")
	backend.Close()
	rec := httptest.NewRecorder()
	forwardMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil), addr)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}
