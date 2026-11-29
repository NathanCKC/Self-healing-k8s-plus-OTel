package main

import (
	"fmt"
	"encoding/json"
	"log"
	"net/http"
	"time"
	"os"
)

// Function to get env and fallback
func getEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// Message structure for worker respose
type WorkMessage struct {
	Result string `json:"result"`
	TookMS int64 `json:"took_ms"`
}
type GatewayResponse struct {
	Gateway string `json:"gateway"`
	Worker WorkMessage `json:"worker"`
}

func main() {

	// Get PORT and WORKER_URL env
	port := getEnv("PORT", "8080")
	addr := ":" + port
	workerUrl := getEnv("WORKER_URL", "http://localhost:8081")
	workerAddr := workerUrl + "/work"

	// Create Router
	mux := http.NewServeMux()

	// Healthz endpoint
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	// Create client with timeout
        client := &http.Client{
                Timeout: 2 * time.Second,
        }

	// Worker endpoint
	mux.HandleFunc("GET /work", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// GET request worker
		cResp, cErr := client.Get(workerAddr)

		var wm WorkMessage
		if cErr != nil {
			//...

			return
		}
		defer cResp.Body.Close()

		if cResp.StatusCode != http.StatusOK {
			//...

			return
		}

		var wm WorkMessage
		if err := json.NewDecoder(cResp.Body).Decode(&wm); err != nil {
			//...

			return
		}


		response := GatewayResponse{
			Gateway: "ok",
			Worker: wm,
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			log.Printf("encode response: %v", err)
		}
	})


	srv := &http.Server{
		Addr: addr,
		Handler: mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout: 60 * time.Second,
	}

	fmt.Printf("Starting server on http://localhost%s\n", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server failed: %v", err)
	}
}
