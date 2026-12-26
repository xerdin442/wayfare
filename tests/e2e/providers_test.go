//go:build e2e

package e2e

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/xerdin442/wayfare/shared/contracts"
)

const (
	routeDistance = 10_000.0 // metres
	routeDuration = 1_200.0  // seconds
)

// providers stands in for OSRM, OpenWeather and Paystack, and records what Paystack
// was asked to do.
type providers struct {
	port int

	mu        sync.Mutex
	checkouts []contracts.PaystackCheckoutRequest
	transfers []contracts.TransferDetails
}

func startProviders(t *testing.T) *providers {
	t.Helper()

	p := &providers{}
	paystack := func(handle http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+paystackSecret {
				t.Errorf("%s was called without the Paystack key", r.URL.Path)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			handle(w, r)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /route/v1/driving/", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, map[string]any{"routes": []any{map[string]any{
			"distance": routeDistance,
			"duration": routeDuration,
			"geometry": map[string]any{"type": "LineString", "coordinates": [][]float64{
				{pickup.Longitude, pickup.Latitude}, {destination.Longitude, destination.Latitude},
			}},
		}}})
	})
	mux.HandleFunc("GET /data/2.5/weather", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, map[string]any{"weather": []any{map[string]any{"id": 800, "main": "Clear"}}})
	})
	mux.HandleFunc("POST /transaction/initialize", paystack(func(w http.ResponseWriter, r *http.Request) {
		var req contracts.PaystackCheckoutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("invalid checkout request: %v", err)
		}
		p.mu.Lock()
		p.checkouts = append(p.checkouts, req)
		p.mu.Unlock()

		respond(w, map[string]any{"status": true, "data": map[string]any{
			"authorization_url": "https://checkout.example/" + req.Reference,
			"reference":         req.Reference,
		}})
	}))
	mux.HandleFunc("POST /transfer/bulk", paystack(func(w http.ResponseWriter, r *http.Request) {
		var req contracts.BulkTransferPayload
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("invalid transfer request: %v", err)
		}

		results := make([]map[string]any, 0, len(req.Transfers))
		p.mu.Lock()
		for _, transfer := range req.Transfers {
			p.transfers = append(p.transfers, *transfer)
			results = append(results, map[string]any{"reference": transfer.Reference, "status": "pending"})
		}
		p.mu.Unlock()

		respond(w, map[string]any{"status": true, "data": results})
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})

	// The services call in from containers, so loopback isn't enough
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("failed to start fake providers: %v", err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: mux}}
	server.Start()
	t.Cleanup(server.Close)

	p.port = listener.Addr().(*net.TCPAddr).Port
	return p
}

func respond(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (p *providers) sentCheckouts() []contracts.PaystackCheckoutRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.checkouts)
}

func (p *providers) sentTransfers() []contracts.TransferDetails {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.transfers)
}
