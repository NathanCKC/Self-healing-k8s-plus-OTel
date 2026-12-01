package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/filters"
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

	// Tracer init
	tp, err := initTracer(context.Background())
	if err != nil {
		log.Fatalf("init tracer: %v", err)
	}

	// Meter init
	mp, err := initMeter(context.Background())
	if err != nil {
		log.Fatalf("init meter: %v", err)
	}

	// Get port
	port := getEnv("PORT", "8081")
	addr := ":" + port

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

	// Work endpoint
	mux.HandleFunc("GET /work", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// Start timer
		start := time.Now()

		// Work for a random time
		delay := 50 + rand.N(151)
		select {
		case <-time.After(time.Duration(delay) * time.Millisecond):

		case <-r.Context().Done(): //connection ended before the work done
			log.Printf("work cancelled after %dms: %v", time.Since(start).Milliseconds(), r.Context().Err())
			return
		}

		tookms := time.Since(start).Milliseconds()

		response := WorkMessage{
			Result: "done",
			TookMS: tookms,
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			log.Printf("encode response: %v", err)
		}
	})

	// A context that's cancelled on SIGTERM or Ctrl+C
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	// Run the server in the background
	go func() {
		log.Printf("starting server on http://localhost%s\n", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server failed: %v", err)
		}
	}()

	// Block until a signal arrives
	<-ctx.Done()

	// Shut down, giving in-flight requests up to 10 s
	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("forced shutdown: %v", err)
	}
	log.Println("server stopped")

	// Tracer and Meter shutdown with 5 s flush
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFlush()
	if err := tp.Shutdown(flushCtx); err != nil {
		log.Printf("tracer shutdown: %v", err)
	}
	if err := mp.Shutdown(flushCtx); err != nil {
		log.Printf("meter shutdown: %v", err)
	}

}
