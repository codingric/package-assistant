package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

var version = "dev"

type H map[string]any

// CloudMailInPayload struct represents the JSON payload from CloudMailIn.
type CloudMailInPayload struct {
	Headers struct {
		From    string `json:"from"`
		Subject string `json:"subject"`
	} `json:"headers"`
	HTML string `json:"html"`
}

func (p CloudMailInPayload) isEmpty() bool {
	return p.Headers.From == "" && p.Headers.Subject == "" && p.HTML == ""
}

// readPayload decodes a CloudMailIn webhook body. Home Assistant's
// rest_command posts the raw CloudMailIn JSON; other callers may wrap it in a
// "payload" object. Some senders double-encode the wrapper as a JSON string.
func readPayload(r *http.Request) (CloudMailInPayload, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return CloudMailInPayload{}, fmt.Errorf("reading request body: %w", err)
	}

	var payload CloudMailInPayload
	directErr := json.Unmarshal(body, &payload)
	if directErr == nil && !payload.isEmpty() {
		return payload, nil
	}

	var envelope struct {
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && len(envelope.Payload) > 0 {
		var wrapped CloudMailInPayload
		if err := json.Unmarshal(envelope.Payload, &wrapped); err == nil && !wrapped.isEmpty() {
			return wrapped, nil
		}

		var encoded string
		if err := json.Unmarshal(envelope.Payload, &encoded); err == nil {
			if err := json.Unmarshal([]byte(encoded), &wrapped); err == nil && !wrapped.isEmpty() {
				return wrapped, nil
			}
		}
	}

	if directErr != nil {
		return CloudMailInPayload{}, fmt.Errorf("decoding JSON payload: %w", directErr)
	}
	return CloudMailInPayload{}, fmt.Errorf("empty payload")
}

// makeParseHandler handles incoming mail payloads from CloudMailIn. It
// responds 200 only for completed delivery notifications, preserving the
// existing Home Assistant notification trigger; every other classification
// returns 400. Callers must tolerate the inference latency.
func makeParseHandler(classifier Classifier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Only POST method is accepted", http.StatusMethodNotAllowed)
			return
		}

		payload, err := readPayload(r)
		if err != nil {
			log.Printf("Rejecting payload from %s, UA %q: %v", clientIP(r), r.UserAgent(), err)
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}

		log.Printf("Received payload: %s (%s) from %s\n", payload.Headers.Subject, payload.Headers.From, clientIP(r))

		// Detached from the request context: a caller disconnect must not
		// abort an in-flight classification on the slow LLM.
		info, err := classifier.Classify(context.Background(), payload)
		if err != nil {
			log.Printf("Classification failed: %v", err)
			http.Error(w, "Classification failed", http.StatusBadGateway)
			return
		}
		if !info.IsDelivered() {
			log.Printf("Not a delivery: %s (provider %q, order %q)", info.Classification, info.Provider, info.OrderNumber)
			http.Error(w, "Not a delivery", http.StatusBadRequest)
			return
		}

		log.Printf("Delivery from %s, order %s", info.Provider, info.OrderNumber)
		writeJSON(w, http.StatusOK, info)
	}
}

// makeClassifyHandler classifies any CloudMailIn payload and returns the
// three-way verdict as JSON, regardless of classification.
func makeClassifyHandler(classifier Classifier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Only POST method is accepted", http.StatusMethodNotAllowed)
			return
		}

		payload, err := readPayload(r)
		if err != nil {
			log.Printf("Rejecting payload from %s, UA %q: %v", clientIP(r), r.UserAgent(), err)
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}

		log.Printf("Classifying payload: %s (%s) from %s\n", payload.Headers.Subject, payload.Headers.From, clientIP(r))

		info, err := classifier.Classify(context.Background(), payload)
		if err != nil {
			log.Printf("Classification failed: %v", err)
			http.Error(w, "Classification failed", http.StatusBadGateway)
			return
		}

		log.Printf("Classification: %s (provider %q, order %q)", info.Classification, info.Provider, info.OrderNumber)
		writeJSON(w, http.StatusOK, info)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

// makeHealthHandler reports whether the LLM backend is available, suitable
// for use as a readiness probe.
func makeHealthHandler(classifier Classifier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Only GET method is accepted", http.StatusMethodNotAllowed)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := classifier.Healthy(ctx); err != nil {
			log.Printf("Health check failed: %v", err)
			http.Error(w, "LLM unavailable", http.StatusServiceUnavailable)
			return
		}

		writeJSON(w, http.StatusOK, H{"status": "ok"})
	}
}

// clientIP returns the originating client IP, honoring X-Forwarded-For when
// the service sits behind an ingress.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.Index(xff, ","); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return xff
	}
	return r.RemoteAddr
}

func main() {
	log.Printf("Version: %s", version)

	client := NewLLMClientFromEnv()
	log.Printf("Using LLM API at %s (model %s)", client.apiURL, client.model)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := client.Healthy(ctx)
	cancel()
	if err != nil {
		log.Printf("WARNING: LLM API health check failed: %v — /parse will fail until the configured URL serves the LLM", err)
	} else {
		log.Println("LLM API health check passed")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/parse", makeParseHandler(client))
	mux.HandleFunc("/classify", makeClassifyHandler(client))
	mux.HandleFunc("/health", makeHealthHandler(client))

	port := getenv("PORT", "8080")
	log.Printf("Server starting on port %s", port)
	if err := http.ListenAndServe(":"+port, mux); err != nil {
		log.Fatalf("Server failed to start: %v", err)
	}
}
