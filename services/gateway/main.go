package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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

func main() {

	// init tracer
	tp, err := initTracer(context.Background())
	if err != nil {
		log.Fatalf("init tracer: %v", err)
	}

	// Meter init
	mp, err := initMeter(context.Background())
	if err != nil {
		log.Fatalf("init meter: %v", err)
	}

	// Get PORT and WORKER_URL env
	port := getEnv("PORT", "8080")
	addr := ":" + port
	workerURL := getEnv("WORKER_URL", "http://localhost:8081")
	workerAddr := workerURL + "/work"

	// Create Router
	mux := http.NewServeMux()

	// Wrap otelhttp.Newhandler around mux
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

	// Healthz endpoint
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	// Create client with timeout
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: otelhttp.NewTransport(http.DefaultTransport),
	}

	// Worker endpoint
	mux.HandleFunc("GET /work", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// New http context and GET request worker
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, workerAddr, nil)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gateway internal server error.")
			log.Printf("Could not create http request: %v", err)
			return
		}

		cResp, cErr := client.Do(req)

		if cErr != nil {
			if r.Context().Err() != nil {
				log.Printf("User closed the connection: %v", r.Context().Err())
				return
			}

			var netErr net.Error
			if errors.As(cErr, &netErr) && netErr.Timeout() {
				writeError(w, http.StatusGatewayTimeout, "Worker timeout.")
				log.Printf("Worker timeout: %v", cErr)
				return
			}

			writeError(w, http.StatusBadGateway, "Worker unreachable.")
			log.Printf("Worker unreachable: %v", cErr)
			return
		}
		defer cResp.Body.Close()

		if cResp.StatusCode != http.StatusOK {
			writeError(w, http.StatusBadGateway, "Worker answered with failure.")
			log.Printf("Error, worker status: %d", cResp.StatusCode)
			return
		}

		var wm WorkMessage
		if err := json.NewDecoder(cResp.Body).Decode(&wm); err != nil {
			writeError(w, http.StatusBadGateway, "Invalid worker respond.")
			log.Printf("Error decoding worker response: %v", err)
			return
		}

		response := GatewayResponse{
			Gateway: "ok",
			Worker:  wm,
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
