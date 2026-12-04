package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// noDelay is the "work" for tests that just need it to finish instantly.
func noDelay() time.Duration { return 0 }

func TestHealthz(t *testing.T) {
	rec := httptest.NewRecorder()
	newMux(&worker{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "ok\n" {
		t.Errorf("body = %q, want %q", got, "ok\n")
	}
}

func TestWorkSuccess(t *testing.T) {
	wk, err := newWorker(1, 0, noDelay)
	if err != nil {
		t.Fatalf("newWorker: %v", err) // Fatalf: nothing below makes sense without a worker
	}

	rec := httptest.NewRecorder()
	newMux(wk).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/work", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	var msg WorkMessage
	if err := json.NewDecoder(rec.Body).Decode(&msg); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if msg.Result != "done" {
		t.Errorf("result = %q, want %q", msg.Result, "done")
	}
}

func TestWorkQueueFull(t *testing.T) {
	started := make(chan struct{}) // A tells the test: "I'm holding the slot"
	release := make(chan struct{}) // the test tells A: "you can finish now"

	// 1 slot, no queue: while A holds the slot, any other request must be rejected.
	wk, err := newWorker(1, 0, func() time.Duration {
		close(started) // only A gets this far; B is rejected before the work stage
		<-release
		return 0
	})
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}
	mux := newMux(wk)

	// Request A, in a goroutine, because it will block holding the slot.
	done := make(chan struct{})
	go func() {
		defer close(done)
		recA := httptest.NewRecorder()
		mux.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/work", nil))
		if recA.Code != http.StatusOK {
			t.Errorf("request A: status = %d, want %d", recA.Code, http.StatusOK) // Errorf, never Fatalf, in a goroutine
		}
	}()

	<-started // A now holds the only slot: no guessing with time.Sleep

	// Request B: must be rejected immediately.
	recB := httptest.NewRecorder()
	mux.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/work", nil))
	if recB.Code != http.StatusServiceUnavailable {
		t.Errorf("request B: status = %d, want %d", recB.Code, http.StatusServiceUnavailable)
	}
	if recB.Header().Get("Retry-After") == "" {
		t.Error("request B: missing Retry-After header")
	}

	close(release) // let A finish
	<-done         // and wait for it, so the test doesn't end while A is still running
}

func TestWorkCancelledDuringWork(t *testing.T) {
	wk, err := newWorker(1, 0, func() time.Duration { return time.Hour }) // "work" that would never finish
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the caller has already given up

	req := httptest.NewRequest(http.MethodGet, "/work", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	newMux(wk).ServeHTTP(rec, req)

	if rec.Code != 499 {
		t.Errorf("status = %d, want 499", rec.Code)
	}
}

func TestWorkCancelledInQueue(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	wk, err := newWorker(1, 1, func() time.Duration {
		close(started)
		<-release
		return 0
	})
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}
	mux := newMux(wk)

	done := make(chan struct{})
	go func() {
		defer close(done)
		recA := httptest.NewRecorder()
		mux.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/work", nil))
		if recA.Code != http.StatusOK {
			t.Errorf("request A: status = %d, want %d", recA.Code, http.StatusOK)
		}
	}()

	<-started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	recB := httptest.NewRecorder()
	mux.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/work", nil).WithContext(ctx))

	if recB.Code != 499 {
		t.Errorf("request B: status = %d, want 499", recB.Code)
	}
	if got := wk.waiting.Load(); got != 0 {
		t.Errorf("waiting = %d, want 0 after cancellation", got)
	}

	close(release)
	<-done
}
