package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandleWork(t *testing.T) {
	tests := []struct {
		name           string
		worker         http.HandlerFunc // how the fake worker behaves
		wantStatus     int
		wantRetryAfter string // "" = don't check
	}{
		{
			name: "worker ok",
			worker: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"result":"done","took_ms":5}`))
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "worker returns 500",
			worker: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			wantStatus: http.StatusBadGateway,
		},
		{
			name: "worker overloaded",
			worker: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(503)
			},
			wantStatus:     http.StatusServiceUnavailable,
			wantRetryAfter: "2",
		},
		{
			name: "worker too slow",
			worker: func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(200 * time.Millisecond)
				w.Write([]byte(`{"result":"done","took_ms":200}`))
			},
			wantStatus: http.StatusGatewayTimeout,
		},
		{
			name: "worker returns invalid JSON",
			worker: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"error":"invalid"`))
			},
			wantStatus: http.StatusBadGateway,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := httptest.NewServer(tt.worker) // a real fake worker on a random port
			defer ws.Close()

			g := &gateway{
				client:    &http.Client{Timeout: 100 * time.Millisecond}, // short, so the timeout case is fast
				workerURL: ws.URL,
			}

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/work", nil)
			newMux(g).ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if tt.wantRetryAfter != "" && rec.Header().Get("Retry-After") != tt.wantRetryAfter {
				t.Errorf("Retry-After = %q, want %q", rec.Header().Get("Retry-After"), tt.wantRetryAfter)
			}
		})
	}
}

func TestHealthz(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)

	newMux(&gateway{}).ServeHTTP(rec, req) // /healthz doesn't use the client or URL, so an empty gateway is fine

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "ok\n" {
		t.Errorf("body = %q, want %q", got, "ok\n")
	}
}

func TestWorkerDown(t *testing.T) {
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	ws.Close()

	g := &gateway{
		client:    &http.Client{Timeout: 100 * time.Millisecond},
		workerURL: ws.URL,
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/work", nil)
	newMux(g).ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadGateway, rec.Body.String())
	}
}
