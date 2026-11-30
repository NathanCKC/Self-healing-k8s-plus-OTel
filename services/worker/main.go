package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"time"
	"context"
	"syscall"
	"os/signal"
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

	// Get port
	port := getEnv("PORT", "8081")
	addr := ":" + port

	// Create new request router
	mux := http.NewServeMux()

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

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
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

}
