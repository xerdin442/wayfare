//go:build e2e

package e2e

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/xerdin442/wayfare/shared/contracts"
)

const (
	routeDistance = 10_000.0 // metres
	routeDuration = 1_200.0  // seconds
)

// providers stands in for OSRM, OpenWeather, Paystack and Flutterwave, and records what
// the payment providers were asked to do.
type providers struct {
	port         int
	paystackDown bool // set before the first checkout

	mu        sync.Mutex
	checkouts []contracts.PaystackCheckoutRequest
	transfers []contracts.TransferDetails

	flutterwaveCheckouts []contracts.FlutterwaveCheckoutRequest
}

func startProviders(t *testing.T) *providers {
	t.Helper()

	p := &providers{}
	authorized := func(key string, handle http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+key {
				t.Errorf("%s was called without the provider's key", r.URL.Path)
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
	mux.HandleFunc("POST /transaction/initialize", authorized(paystackSecret, func(w http.ResponseWriter, r *http.Request) {
		var req contracts.PaystackCheckoutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("invalid checkout request: %v", err)
		}
		if req.CallbackURL != "http://localhost/pay" {
			t.Errorf("checkout returns customers to the wrong page: %q", req.CallbackURL)
		}
		p.mu.Lock()
		p.checkouts = append(p.checkouts, req)
		p.mu.Unlock()

		if p.paystackDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		respond(w, map[string]any{"status": true, "data": map[string]any{
			"authorization_url": "https://checkout.example/" + req.Reference,
			"reference":         req.Reference,
		}})
	}))
	mux.HandleFunc("POST /transfer/bulk", authorized(paystackSecret, func(w http.ResponseWriter, r *http.Request) {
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
	mux.HandleFunc("POST /payments", authorized(flutterwaveSecret, func(w http.ResponseWriter, r *http.Request) {
		var req contracts.FlutterwaveCheckoutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("invalid checkout request: %v", err)
		}
		p.mu.Lock()
		if req.Currency != "NGN" || req.RedirectURL != "http://localhost/pay" {
			t.Errorf("checkout is missing a required field: %+v", req)
		}
		p.flutterwaveCheckouts = append(p.flutterwaveCheckouts, req)
		p.mu.Unlock()

		respond(w, map[string]any{"status": "success", "message": "Hosted Link", "data": map[string]any{
			"link": "https://flutterwave.example/" + req.TxRef,
		}})
	}))
	// A charge's ID is its position among the checkouts, starting at 1
	mux.HandleFunc("GET /transactions/{id}/verify", authorized(flutterwaveSecret, func(w http.ResponseWriter, r *http.Request) {
		checkouts := p.sentFlutterwaveCheckouts()
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id < 1 || id > len(checkouts) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		respond(w, map[string]any{"status": "success", "data": flutterwaveCharge(id, checkouts[id-1])})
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

// flutterwaveCharge describes a paid checkout, in naira like Flutterwave does.
func flutterwaveCharge(id int, checkout contracts.FlutterwaveCheckoutRequest) map[string]any {
	return map[string]any{
		"id": id, "tx_ref": checkout.TxRef, "status": "successful",
		"amount": checkout.Amount, "currency": "NGN", "app_fee": 50.5,
	}
}

func (p *providers) sentFlutterwaveCheckouts() []contracts.FlutterwaveCheckoutRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.flutterwaveCheckouts)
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
