package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/types"
)

// sendWebhook posts a webhook to the callback route and returns the response status.
func sendWebhook(t *testing.T, bus *mockBus, header, signature, body string) int {
	t.Helper()
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/callback", buildTestHandler(t, bus).HandlePaymentCallback)

	req := httptest.NewRequest("POST", "/callback", strings.NewReader(body))
	if header != "" {
		req.Header.Set(header, signature)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Code
}

func sendPaystackWebhook(t *testing.T, bus *mockBus, body string) int {
	t.Helper()
	return sendWebhook(t, bus, "x-paystack-signature", computeHMACSHA512("test-paystack-secret", body), body)
}

func sendFlutterwaveWebhook(t *testing.T, bus *mockBus, body string) int {
	t.Helper()
	return sendWebhook(t, bus, "verif-hash", "test-flw-hash", body)
}

func TestHandlePaymentCallback_RejectsInvalidWebhooks(t *testing.T) {
	const (
		paystack    = "x-paystack-signature"
		flutterwave = "verif-hash"
		charge      = `{"event":"charge.success","data":{"reference":"ref-123","amount":500000}}`
	)
	signed := func(body string) string { return computeHMACSHA512("test-paystack-secret", body) }

	tests := []struct{ name, header, signature, body string }{
		{"no signature", "", "", charge},
		{"invalid paystack signature", paystack, "invalid", charge},
		{"paystack signature made with another key", paystack, computeHMACSHA512("another-secret", charge), charge},
		{"body changed after signing", paystack, signed(charge), strings.Replace(charge, "500000", "900000", 1)},
		{"signed paystack body that isn't JSON", paystack, signed("event=charge.success"), "event=charge.success"},
		{"unsupported paystack event", paystack, signed(`{"event":"refund.processed"}`), `{"event":"refund.processed"}`},
		{"invalid flutterwave hash", flutterwave, "invalid", `{"event":"charge.completed"}`},
		{"flutterwave body that isn't JSON", flutterwave, "test-flw-hash", "event=charge.completed"},
		{"unsupported flutterwave event", flutterwave, "test-flw-hash", `{"event":"transfer.completed"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := &mockBus{}
			if code := sendWebhook(t, bus, tt.header, tt.signature, tt.body); code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", code)
			}
			if len(bus.publishCalls) != 0 {
				t.Fatalf("a rejected webhook was published: %+v", bus.publishCalls)
			}
		})
	}
}

// A provider only sends a webhook again when it gets an error back.
func TestHandlePaymentCallback_AsksForRetryWhenPublishFails(t *testing.T) {
	bus := &mockBus{publishFn: func(context.Context, messaging.AmqpExchange, messaging.AmqpEvent, messaging.AmqpMessage) error {
		return errors.New("broker unavailable")
	}}

	if code := sendPaystackWebhook(t, bus, `{"event":"charge.success"}`); code != http.StatusInternalServerError {
		t.Errorf("paystack: expected 500, got %d", code)
	}
	if code := sendFlutterwaveWebhook(t, bus, `{"event":"charge.completed"}`); code != http.StatusInternalServerError {
		t.Errorf("flutterwave: expected 500, got %d", code)
	}
}

func TestHandleInitiateCheckout_EmptyBody(t *testing.T) {
	c, w := setupAuthTestContext("rider-123", types.RoleRider)
	c.Request.Method = "POST"
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "id", Value: "trip-1"}}

	h := buildTestHandler(t, nil)
	h.HandleInitiateCheckout(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandlePaymentCallback_PaystackChargeIsPublished(t *testing.T) {
	want := contracts.PaymentMetadata{TripID: "trip-1", UserID: "rider-1", TripRating: 5, RiderComment: "Smooth ride", DriverTip: 20_000}

	object := `{"trip_id":"trip-1","user_id":"rider-1","trip_rating":5,"rider_comment":"Smooth ride","driver_tip":20000}`
	for name, metadata := range map[string]string{"object": object, "string": strconv.Quote(object)} {
		t.Run("metadata as "+name, func(t *testing.T) {
			bus := &mockBus{}
			// 5,000 naira fare plus a 200 naira tip
			body := `{"event":"charge.success","data":{"reference":"ref-123","status":"success","amount":520000,"fees":7800,"metadata":` + metadata + `}}`
			if code := sendPaystackWebhook(t, bus, body); code != http.StatusOK {
				t.Fatalf("expected 200, got %d", code)
			}

			payload := publishedWebhook(t, bus)
			if payload.Provider != types.ProviderPaystack || payload.PaystackWebhook == nil || payload.FlutterwaveWebhook != nil {
				t.Fatalf("expected only a paystack webhook, got %+v", payload)
			}
			webhook := payload.PaystackWebhook
			if webhook.Event != "charge.success" || webhook.Data.Reference != "ref-123" || webhook.Data.Status != "success" ||
				webhook.Data.Amount != 520_000 || webhook.Data.ProcessingFee != 7_800 {
				t.Fatalf("published charge differs: %+v", webhook)
			}
			if webhook.Data.Metadata.PaymentMetadata != want {
				t.Fatalf("metadata = %+v, want %+v", webhook.Data.Metadata.PaymentMetadata, want)
			}
		})
	}
}

func TestHandlePaymentCallback_PaystackTransferIsPublished(t *testing.T) {
	for _, status := range []string{"success", "failed", "reversed"} {
		t.Run(status, func(t *testing.T) {
			bus := &mockBus{}
			// Transfers carry no checkout metadata
			body := `{"event":"transfer.` + status + `","data":{"reference":"txn-1","status":"` + status + `","amount":490000,` +
				`"metadata":null,"recipient":{"email":null,"recipient_code":"RCP_1"}}}`
			if code := sendPaystackWebhook(t, bus, body); code != http.StatusOK {
				t.Fatalf("expected 200, got %d", code)
			}

			webhook := publishedWebhook(t, bus).PaystackWebhook
			if webhook == nil || webhook.Event != "transfer."+status || webhook.Data.Reference != "txn-1" || webhook.Data.Status != status ||
				webhook.Data.Amount != 490_000 || webhook.Data.Recipient.RecipientCode != "RCP_1" {
				t.Fatalf("published transfer differs: %+v", webhook)
			}
		})
	}
}

func TestHandlePaymentCallback_FlutterwaveChargeIsPublished(t *testing.T) {
	bus := &mockBus{}
	// Flutterwave sends naira, so a tip or a returns payment can include kobo
	body := `{"event":"charge.completed","data":{"id":77,"tx_ref":"ref-456","amount":5200.5,"currency":"NGN","app_fee":72.81,"status":"successful"},` +
		`"event.type":"BANK_TRANSFER_TRANSACTION"}`
	if code := sendFlutterwaveWebhook(t, bus, body); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}

	payload := publishedWebhook(t, bus)
	if payload.Provider != types.ProviderFlutterwave || payload.FlutterwaveWebhook == nil || payload.PaystackWebhook != nil {
		t.Fatalf("expected only a flutterwave webhook, got %+v", payload)
	}
	webhook := payload.FlutterwaveWebhook
	if webhook.Event != "charge.completed" || webhook.Data.ID != 77 || webhook.Data.TxRef != "ref-456" ||
		webhook.Data.Status != "successful" || webhook.Data.Amount != 5200.5 || webhook.Data.ProcessingFee != 72.81 {
		t.Fatalf("published charge differs: %+v", webhook)
	}
}

func publishedWebhook(t *testing.T, bus *mockBus) messaging.PaymentWebhookPayload {
	t.Helper()

	if len(bus.publishCalls) != 1 {
		t.Fatalf("expected 1 published message, got %d", len(bus.publishCalls))
	}
	call := bus.publishCalls[0]
	if call.Exchange != messaging.ServicesExchange || call.RoutingKey != messaging.PaymentEventWebhookReceived {
		t.Fatalf("published %s to %s", call.RoutingKey, call.Exchange)
	}

	var payload messaging.PaymentWebhookPayload
	if err := json.Unmarshal(call.Msg.Data, &payload); err != nil {
		t.Fatalf("failed to decode published payload: %v", err)
	}
	return payload
}

// newCheckoutContext builds a checkout request. A non-empty tripId targets the ride-fare
// route; an empty one targets the driver returns route.
func newCheckoutContext(role types.UserRole, tripId, body string) (*gin.Context, *httptest.ResponseRecorder) {
	c, w := setupAuthTestContext("user-123", role)
	c.Request = httptest.NewRequest("POST", "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if tripId != "" {
		c.Params = gin.Params{{Key: "id", Value: tripId}}
	}
	return c, w
}

func TestHandleInitiateCheckout_RejectsWrongRole(t *testing.T) {
	cases := map[string]struct {
		role   types.UserRole
		tripId string
	}{
		"driver paying a ride fare": {types.RoleDriver, "trip-1"},
		"rider paying returns":      {types.RoleRider, ""},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, w := newCheckoutContext(tc.role, tc.tripId, `{"email":"user@test.com","tripRating":5}`)
			h := buildTestHandler(t, nil)
			h.HandleInitiateCheckout(c)

			if w.Code != http.StatusForbidden {
				t.Fatalf("expected 403, got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestHandleInitiateCheckout_RideFareRequiresRating(t *testing.T) {
	c, w := newCheckoutContext(types.RoleRider, "trip-1", `{"email":"user@test.com"}`)
	h := buildTestHandler(t, nil)
	h.HandleInitiateCheckout(c)

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "tripRating") {
		t.Fatalf("expected 400 for a missing tripRating, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleInitiateCheckout_RejectsNegativeTip(t *testing.T) {
	c, w := newCheckoutContext(types.RoleRider, "trip-1", `{"email":"user@test.com","tripRating":5,"driverTip":-500}`)
	h := buildTestHandler(t, nil)
	h.HandleInitiateCheckout(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a negative tip, got %d: %s", w.Code, w.Body.String())
	}
}
