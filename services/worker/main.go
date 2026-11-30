package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"time"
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

	fmt.Printf("Starting server on http://localhost%s\n", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server failed: %v", err)
	}
}
