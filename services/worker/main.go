package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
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

	// ---------- Custom metric ----------
	meter := otel.Meter("worker")

	// Worker jobs
	jobs, err := meter.Int64Counter("worker.jobs",
		metric.WithDescription("Jobs handled by the worker, by result"),
	)
	if err != nil {
		slog.Error("failed to create meter counter", "error", err)
		os.Exit(1)
	}

	bounds := []float64{0.01, 0.025, 0.05, 0.075, 0.1, 0.125, 0.15, 0.2, 0.3, 0.5, 1.0}
	jobDuration, err := meter.Float64Histogram("worker.job.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Time spent doing the work"),
		metric.WithExplicitBucketBoundaries(bounds...), // boundaries for 0.05–0.2 s
	)
	if err != nil {
		slog.Error("failed to create meter histogram", "error", err)
		os.Exit(1)
	}

	inFlight, err := meter.Int64UpDownCounter("worker.jobs.in_flight",
		metric.WithDescription("Number of jobs holding a slot"),
	)
	if err != nil {
		slog.Error("failed to create meter worker jobs in flight", "error", err)
		os.Exit(1)
	}

	queued, err := meter.Int64UpDownCounter("worker.jobs.queued",
		metric.WithDescription("Number of requests waiting for a slot."),
	)
	if err != nil {
		slog.Error("failed to create meter worker jobs queued", "error", err)
		os.Exit(1)
	}

	bounds2 := []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2}
	queueWait, err := meter.Float64Histogram("worker.queue.wait",
		metric.WithUnit("s"),
		metric.WithDescription("Time spent waiting for a free slot."),
		metric.WithExplicitBucketBoundaries(bounds2...),
	)
	if err != nil {
		slog.Error("failed to create meter time spent waiting for a free slot", "error", err)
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
	sem := make(chan struct{}, maxConcurrent)

	//
	maxQueue, err := strconv.Atoi(getEnv("WORKER_MAX_QUEUE", "20"))
	if err != nil || maxQueue < 0 {
		slog.Error("invalid WORKER_MAX_QUEUE", "value", os.Getenv("WORKER_MAX_QUEUE"))
		os.Exit(1)
	}
	var waiting atomic.Int64

	// Create new request router
	mux := http.NewServeMux()

	// Tracer wrap mux
	handler := otelhttp.NewHandler(mux, "http.server",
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

	// healthz endpoint
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	// Helper func for canceled job
	cancelJob := func(w http.ResponseWriter, r *http.Request, stage string, start time.Time) {
		ctx := r.Context()
		span := trace.SpanFromContext(ctx)
		span.SetStatus(codes.Error, "work cancelled: client gave up")
		slog.WarnContext(ctx, "work cancelled",
			"stage", stage, // "queue" or "work": where it gave up
			"elapsed_ms", time.Since(start).Milliseconds(),
			"error", ctx.Err())
		jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "canceled")))
		w.WriteHeader(499)
	}

	// Work endpoint
	mux.HandleFunc("GET /work", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		ctx := r.Context()

		// Shed load when the queue full
		if waiting.Add(1) > int64(maxQueue) {
			waiting.Add(-1)
			trace.SpanFromContext(ctx).SetStatus(codes.Error, "queue full: request rejected")
			slog.WarnContext(ctx, "request rejected", "reason", "queue full", "max_queue", maxQueue)
			jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "rejected")))
			w.Header().Set("Retry-After", "15")
			w.WriteHeader(503) // the worker has no writeError helper; WriteHeader is enough
			return
		}

		// Queue
		queueStart := time.Now()
		queued.Add(ctx, 1)
		select {
		case sem <- struct{}{}: // got a slot
			queued.Add(ctx, -1) // no longer waiting
			waiting.Add(-1)
		case <-ctx.Done(): // gave up while still waiting
			queued.Add(ctx, -1)
			waiting.Add(-1)
			cancelJob(w, r, "queue", queueStart)
			return
		}
		defer func() { <-sem }() // give the slot back, whatever happens next

		inFlight.Add(ctx, 1)
		defer inFlight.Add(ctx, -1)
		queueWait.Record(ctx, time.Since(queueStart).Seconds())

		// Start timer
		start := time.Now()
		// Work for a random time
		delay := 50 + rand.N(151)
		select {
		case <-time.After(time.Duration(delay) * time.Millisecond):
			jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "ok")))
			jobDuration.Record(ctx, time.Since(start).Seconds())
		case <-ctx.Done(): //connection ended before the work done
			cancelJob(w, r, "work", start)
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
	})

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
