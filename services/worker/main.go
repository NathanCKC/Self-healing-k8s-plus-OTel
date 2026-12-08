package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/filters"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Get Port from enviroment variable (or fallback) function
func getEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// Message structure for JSON response
type WorkMessage struct {
	Result string `json:"result"`
	TookMS int64  `json:"took_ms"`
}

type worker struct {
	sem      chan struct{}
	maxQueue int
	waiting  atomic.Int64
	delay    func() time.Duration

	jobs        metric.Int64Counter
	jobDuration metric.Float64Histogram
	inFlight    metric.Int64UpDownCounter
	queued      metric.Int64UpDownCounter
	queueWait   metric.Float64Histogram

	// Fault injection (Experiment 03): bytes kept forever per successful job. 0 = off.
	leakBytes int
	leakMu    sync.Mutex
	leaked    [][]byte
}

func newWorker(maxConcurrent, maxQueue int, delay func() time.Duration) (*worker, error) {

	meter := otel.Meter("worker")
	wk := &worker{
		sem:      make(chan struct{}, maxConcurrent),
		maxQueue: maxQueue,
		delay:    delay,
	}

	var err error
	wk.jobs, err = meter.Int64Counter("worker.jobs",
		metric.WithDescription("Jobs handled by the worker, by result"),
	)
	if err != nil {
		return nil, fmt.Errorf("create worker.jobs: %w", err)
	}

	bounds := []float64{0.01, 0.025, 0.05, 0.075, 0.1, 0.125, 0.15, 0.2, 0.3, 0.5, 1.0}
	wk.jobDuration, err = meter.Float64Histogram("worker.job.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Time spent doing the work"),
		metric.WithExplicitBucketBoundaries(bounds...),
	)
	if err != nil {
		return nil, fmt.Errorf("create worker.job.duration: %w", err)
	}

	wk.inFlight, err = meter.Int64UpDownCounter("worker.jobs.in_flight",
		metric.WithDescription("Number of jobs holding a slot"),
	)
	if err != nil {
		return nil, fmt.Errorf("create worker.jobs.in_flight: %w", err)
	}

	wk.queued, err = meter.Int64UpDownCounter("worker.jobs.queued",
		metric.WithDescription("Number of requests waiting for a slot."),
	)
	if err != nil {
		return nil, fmt.Errorf("create worker.jobs.queued: %w", err)
	}

	bounds2 := []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2}
	wk.queueWait, err = meter.Float64Histogram("worker.queue.wait",
		metric.WithUnit("s"),
		metric.WithDescription("Time spent waiting for a free slot."),
		metric.WithExplicitBucketBoundaries(bounds2...),
	)
	if err != nil {
		return nil, fmt.Errorf("create worker.queue.wait: %w", err)
	}

	return wk, nil
}

func (wk *worker) cancelJob(w http.ResponseWriter, r *http.Request, stage string, start time.Time) {
	ctx := r.Context()
	trace.SpanFromContext(ctx).SetStatus(codes.Error, "work cancelled: client gave up")
	slog.WarnContext(ctx, "work cancelled",
		"stage", stage,
		"elapsed_ms", time.Since(start).Milliseconds(),
		"error", ctx.Err())
	wk.jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "canceled")))
	w.WriteHeader(499)
}

func (wk *worker) handleWork(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	ctx := r.Context()

	queueStart := time.Now()
	// ===== Try for a free slot right away (no queueing) =====
	select {
	case wk.sem <- struct{}{}:
		// got a slot immediately: not counted as waiting

	default:
		// ===== No free slot: shed load if the queue is full =====
		if wk.waiting.Add(1) > int64(wk.maxQueue) {
			wk.waiting.Add(-1)
			trace.SpanFromContext(ctx).SetStatus(codes.Error, "queue full: request rejected")
			slog.WarnContext(ctx, "request rejected", "reason", "queue full", "max_queue", wk.maxQueue)
			wk.jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "rejected")))
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		// ===== Wait in the queue for a slot =====
		wk.queued.Add(ctx, 1)
		select {
		case wk.sem <- struct{}{}:
			wk.queued.Add(ctx, -1)
			wk.waiting.Add(-1)
		case <-ctx.Done():
			wk.queued.Add(ctx, -1)
			wk.waiting.Add(-1)
			wk.cancelJob(w, r, "queue", queueStart)
			return
		}
	}
	defer func() { <-wk.sem }()

	wk.inFlight.Add(ctx, 1)
	defer wk.inFlight.Add(ctx, -1)
	wk.queueWait.Record(ctx, time.Since(queueStart).Seconds())

	// Start timer
	start := time.Now()
	// Work for a random time
	delay := wk.delay()
	select {
	case <-time.After(delay):
		wk.jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "ok")))
		wk.jobDuration.Record(ctx, time.Since(start).Seconds())
		// Memory leak experiment
		if wk.leakBytes > 0 {
			wk.leak()
		}
	case <-ctx.Done(): //connection ended before the work done
		wk.cancelJob(w, r, "work", start)
		return
	}

	tookms := time.Since(start).Milliseconds()

	response := WorkMessage{
		Result: "done",
		TookMS: tookms,
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.ErrorContext(ctx, "unable to encode response", "error", err)
	}
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintln(w, "ok")
}

func newMux(wk *worker) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /work", wk.handleWork) // method value: wk is attached
	return mux
}

// leak keeps a buffer that is never freed, to simulate a memory leak.
func (wk *worker) leak() {
	b := make([]byte, wk.leakBytes)
	for i := range b {
		b[i] = byte(i) // write to the buffer, so its pages become resident memory
	}
	wk.leakMu.Lock()
	wk.leaked = append(wk.leaked, b) // the reference that the GC can never clear
	wk.leakMu.Unlock()
}

func main() {

	// Logger init
	initLogger()

	// pprof on localhost only: reachable with kubectl port-forward, not from the cluster network.
	go func() {
		if err := http.ListenAndServe("localhost:6060", nil); err != nil {
			slog.Error("pprof server failed", "error", err)
		}
	}()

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

	// Get port
	port := getEnv("PORT", "8081")
	addr := ":" + port

	// Max worker concurrent
	maxConcurrent, err := strconv.Atoi(getEnv("WORKER_MAX_CONCURRENT", "10"))
	if err != nil || maxConcurrent < 1 {
		slog.Error("invalid WORKER_MAX_CONCURRENT", "value", os.Getenv("WORKER_MAX_CONCURRENT"))
		os.Exit(1)
	}

	//
	maxQueue, err := strconv.Atoi(getEnv("WORKER_MAX_QUEUE", "20"))
	if err != nil || maxQueue < 0 {
		slog.Error("invalid WORKER_MAX_QUEUE", "value", os.Getenv("WORKER_MAX_QUEUE"))
		os.Exit(1)
	}

	leakBytes, err := strconv.Atoi(getEnv("WORKER_LEAK_BYTES", "0"))
	if err != nil || leakBytes < 0 {
		slog.Error("invalid WORKER_LEAK_BYTES", "value", os.Getenv("WORKER_LEAK_BYTES"))
		os.Exit(1)
	}

	// Create request router
	wk, err := newWorker(maxConcurrent, maxQueue, func() time.Duration {
		return time.Duration(50+rand.N(151)) * time.Millisecond
	})
	if err != nil {
		slog.Error("worker init failed", "error", err)
		os.Exit(1)
	}

	wk.leakBytes = leakBytes
	if wk.leakBytes > 0 {
		slog.Warn("memory leak injection enabled", "bytes_per_job", wk.leakBytes)
	}

	handler := otelhttp.NewHandler(newMux(wk), "http.server",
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
			slog.Error("server failed", "error", err)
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
