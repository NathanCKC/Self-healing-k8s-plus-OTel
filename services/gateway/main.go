package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/filters"
)

// Function to get env and fallback
func getEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// Message structure for resposes
type WorkMessage struct {
	Result string `json:"result"`
	TookMS int64  `json:"took_ms"`
}
type GatewayResponse struct {
	Gateway string      `json:"gateway"`
	Worker  WorkMessage `json:"worker"`
}
type ErrorResponse struct {
	Error string `json:"error"`
}

// Helper function
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(ErrorResponse{Error: msg})
}

type gateway struct {
	client    *http.Client
	workerURL string // base URL, e.g. http://worker:8081
}

func (g *gateway) handleWork(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Content-Type", "application/json")

	// New http context and GET request worker
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, g.workerURL+"/work", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gateway internal server error.")
		slog.ErrorContext(r.Context(), "could not create http request", "error", err)
		return
	}

	cResp, cErr := g.client.Do(req)

	if cErr != nil {
		if r.Context().Err() != nil {
			slog.WarnContext(r.Context(), "connection closed by user", "error", r.Context().Err())
			return
		}
		var netErr net.Error
		if errors.As(cErr, &netErr) && netErr.Timeout() {
			writeError(w, http.StatusGatewayTimeout, "Worker timeout.")
			slog.ErrorContext(r.Context(), "worker timeout", "error", cErr)
			return
		}

		writeError(w, http.StatusBadGateway, "Worker unreachable.")
		slog.ErrorContext(r.Context(), "worker unreachable", "error", cErr)
		return
	}
	defer cResp.Body.Close()

	if cResp.StatusCode == http.StatusServiceUnavailable {
		if ra := cResp.Header.Get("Retry-After"); ra != "" {
			w.Header().Set("Retry-After", ra) // pass the hint on to the user
		}
		writeError(w, http.StatusServiceUnavailable, "service busy, retry later")
		slog.WarnContext(r.Context(), "worker overloaded", "status", cResp.StatusCode)
		return
	}

	if cResp.StatusCode != http.StatusOK {
		writeError(w, http.StatusBadGateway, "Worker answered with failure.")
		slog.ErrorContext(r.Context(), "worker status error", "status", cResp.StatusCode)
		return
	}

	var wm WorkMessage
	if err := json.NewDecoder(cResp.Body).Decode(&wm); err != nil {
		writeError(w, http.StatusBadGateway, "Invalid worker respond.")
		slog.ErrorContext(r.Context(), "unable to decode worker response", "error", err)
		return
	}

	response := GatewayResponse{
		Gateway: "ok",
		Worker:  wm,
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.ErrorContext(r.Context(), "unable to encode response", "error", err)
	}
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintln(w, "ok")
}

// handleDeepHealth reports whether the worker is reachable.
// Experiment 04 uses it as a probe target to show why probes shouldn't check dependencies.
func (g *gateway) handleDeepHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.workerURL+"/healthz", nil)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway) // our own fault
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "worker unreachable", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "invalid worker response", http.StatusBadGateway) // the worker answered, but not healthy
		return
	}
	fmt.Fprintln(w, "ok")
}

// newMux builds the routes. main() and the tests both use it,
// so tests exercise the real routing too.
func newMux(g *gateway) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /work", g.handleWork)

	// Deep probe
	mux.HandleFunc("GET /healthz/deep", g.handleDeepHealth)
	return mux
}

func main() {

	// Logger init
	initLogger()

	// Tracer init
	tp, err := initTracer(context.Background())
	if err != nil {
		slog.Error("tracer init failed", "error", err)
		os.Exit(1)
	}

	// Meter init
	mp, err := initMeter(context.Background())
	if err != nil {
		slog.Error("meter init failed", "error", err)
		os.Exit(1)
	}

	// Get PORT and WORKER_URL env
	port := getEnv("PORT", "8080")
	addr := ":" + port
	workerURL := getEnv("WORKER_URL", "http://localhost:8081")

	// Create Router (& client with timeout)
	g := &gateway{
		client:    &http.Client{Timeout: 2 * time.Second, Transport: otelhttp.NewTransport(http.DefaultTransport)},
		workerURL: workerURL,
	}
	handler := otelhttp.NewHandler(newMux(g), "http.server",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return r.Method + " " + r.URL.Path // span name like "GET /work"
		}),
		otelhttp.WithFilter(filters.Not(filters.Path("/healthz"))),
	)

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// A context that's cancelled on SIGTERM or Ctrl+C
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	// Run the server in the background
	go func() {
		slog.Info("server starting", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Server failed", "error", err)
			os.Exit(1)
		}
	}()

	// Block until a signal arrives
	<-ctx.Done()

	// Shut down, giving in-flight requests up to 10 s
	slog.Info("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("forced shutdown", "error", err)
	}
	slog.Info("server stopped")

	// Tracer and Meter shutdown with 5 s flush
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFlush()
	if err := tp.Shutdown(flushCtx); err != nil {
		slog.Error("tracer shutdown", "error", err)
	}
	if err := mp.Shutdown(flushCtx); err != nil {
		slog.Error("meter shutdown", "error", err)
	}

}
