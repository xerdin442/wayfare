package events

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/xerdin442/wayfare/services/payment/internal/secrets"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/retry"
	"github.com/xerdin442/wayfare/shared/types"
	"go.mongodb.org/mongo-driver/v2/bson"
)

var riderID = bson.NewObjectID()

func pendingRideFare() *models.TransactionModel {
	return &models.TransactionModel{
		ID:             bson.NewObjectID(),
		TripID:         bson.NewObjectID(),
		Amount:         500_000,
		ExpectedAmount: 520_050,
		UserID:         riderID,
		TripRating:     4,
		RiderComment:   "good",
		Type:           types.TransactionRideFare,
		Status:         types.PaymentStatusPending,
	}
}

// requireUnsettled checks that a webhook changed nothing and told nobody.
func requireUnsettled(t *testing.T, repoStub *payoutRepoStub, bus *busStub) {
	t.Helper()
	if len(repoStub.updatedTxn) != 0 || len(bus.events) != 0 {
		t.Fatalf("expected no settlement, got statuses %v and events %v", repoStub.updatedTxn, bus.events)
	}
}

// requireFailedPayment checks that the rider was told and the trip still needs payment.
func requireFailedPayment(t *testing.T, repoStub *payoutRepoStub, bus *busStub) {
	t.Helper()
	if !slices.Equal(repoStub.updatedTxn, []string{string(types.PaymentStatusFailed)}) {
		t.Fatalf("transaction statuses = %v, want one failure", repoStub.updatedTxn)
	}
	if msg := published[contracts.WebsocketMessage](t, bus, messaging.AmqpEvent("user."+riderID.Hex())); msg.Type != string(messaging.PaymentEventFailed) {
		t.Fatalf("rider was sent %q, want %q", msg.Type, messaging.PaymentEventFailed)
	}
	if slices.Contains(bus.events, messaging.TripCmdCompleted) {
		t.Fatal("a failed payment must not complete the trip")
	}
}

func TestHandleWebhook_PaystackFailedChargeLeavesTripUnpaid(t *testing.T) {
	txn := pendingRideFare()
	repoStub, bus := &payoutRepoStub{txn: txn}, &busStub{}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

	if err := h.HandleWebhook(context.Background(), paystackDelivery(t, fmt.Sprintf(
		`{"event":"charge.failed","data":{"reference":%q,"status":"failed","amount":520050}}`,
		txn.ID.Hex(),
	))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	requireFailedPayment(t, repoStub, bus)
}

func TestHandleWebhook_FailedPublishLeavesChargeUnsettledForRetry(t *testing.T) {
	returns := pendingRideFare()
	returns.TripID, returns.UserID, returns.DriverID, returns.Type = bson.ObjectID{}, bson.ObjectID{}, bson.NewObjectID(), types.TransactionReturns

	for _, tt := range []struct {
		name  string
		txn   *models.TransactionModel
		event messaging.AmqpEvent
	}{
		{"ride fare", pendingRideFare(), messaging.TripCmdCompleted},
		{"returns", returns, messaging.DriverCmdDetailsUpdate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repoStub, bus := &payoutRepoStub{txn: tt.txn}, &busStub{failEvent: tt.event}
			h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})
			delivery := paystackDelivery(t, fmt.Sprintf(
				`{"event":"charge.success","data":{"reference":%q,"status":"success","amount":520050}}`, tt.txn.ID.Hex()))

			if err := h.HandleWebhook(context.Background(), delivery); err == nil || retry.IsPermanent(err) {
				t.Fatalf("expected a retryable error, got %v", err)
			}
			requireUnsettled(t, repoStub, bus)

			if err := h.HandleWebhook(context.Background(), delivery); err != nil {
				t.Fatalf("retry failed: %v", err)
			}
			if !slices.Contains(bus.events, tt.event) || len(repoStub.updatedTxn) != 1 {
				t.Fatalf("the retry sent %v and settled %v", bus.events, repoStub.updatedTxn)
			}
		})
	}
}

func TestHandleCashPayment_FailedPublishLeavesTripUnpaidForRetry(t *testing.T) {
	repoStub, bus := &payoutRepoStub{}, &busStub{failEvent: messaging.TripCmdCompleted}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})
	delivery := amqpDelivery(t, "payment.cash", messaging.CashPaymentPayload{
		TripID: bson.NewObjectID().Hex(), RiderID: "rider-1", Amount: 500_000,
	})

	if err := h.HandleCashPayment(context.Background(), delivery); err == nil || retry.IsPermanent(err) {
		t.Fatalf("expected a retryable error, got %v", err)
	}
	if len(repoStub.createdTxn) != 0 || len(bus.events) != 0 {
		t.Fatalf("expected nothing to be recorded, got %+v and %v", repoStub.createdTxn, bus.events)
	}

	if err := h.HandleCashPayment(context.Background(), delivery); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if !slices.Contains(bus.events, messaging.TripCmdCompleted) || len(repoStub.createdTxn) != 1 {
		t.Fatalf("the retry sent %v and recorded %+v", bus.events, repoStub.createdTxn)
	}
}

func TestHandleWebhook_PaystackIgnoresSettledAndUnsupportedCharges(t *testing.T) {
	tests := []struct {
		name          string
		txnStatus     types.PaymentStatus
		webhookStatus string
	}{
		{"already settled", types.PaymentStatusSuccess, "success"},
		{"unsupported status", types.PaymentStatusPending, "ongoing"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			txn := pendingRideFare()
			txn.Status = tt.txnStatus
			repoStub, bus := &payoutRepoStub{txn: txn}, &busStub{}
			h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

			if err := h.HandleWebhook(context.Background(), paystackDelivery(t, fmt.Sprintf(
				`{"event":"charge.success","data":{"reference":%q,"status":%q,"amount":520050}}`,
				txn.ID.Hex(), tt.webhookStatus,
			))); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			requireUnsettled(t, repoStub, bus)
		})
	}
}

func TestHandleWebhook_PaystackFailedTransferKeepsPendingPayout(t *testing.T) {
	seq := int64(2)
	txn := &models.TransactionModel{
		ID:                  bson.NewObjectID(),
		DriverID:            bson.NewObjectID(),
		DriverRecipientCode: "rcp_1",
		Amount:              490_000,
		TransferFee:         10_000,
		PayoutSeq:           &seq,
		Type:                types.TransactionPayout,
		Status:              types.PaymentStatusPending,
	}
	repoStub, bus := &payoutRepoStub{txn: txn}, &busStub{}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

	if err := h.HandleWebhook(context.Background(), paystackDelivery(t, fmt.Sprintf(
		`{"event":"transfer.failed","data":{"reference":%q,"status":"failed","amount":490000}}`, txn.ID.Hex(),
	))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !slices.Equal(repoStub.updatedTxn, []string{string(types.PaymentStatusFailed)}) {
		t.Fatalf("transaction statuses = %v, want one failure", repoStub.updatedTxn)
	}
	if want := []messaging.AmqpEvent{messaging.AnalyticsEventUpdate}; !slices.Equal(bus.events, want) {
		t.Fatalf("published %v, want %v, so the next run pays the driver", bus.events, want)
	}
}

func TestHandleWebhook_UnknownProviderIsPermanent(t *testing.T) {
	h := NewPaymentEventsHandler(&payoutRepoStub{}, &busStub{}, &cacheStub{}, &secrets.Secrets{})

	for name, payload := range map[string]messaging.PaymentWebhookPayload{
		"unknown provider": {Provider: "stripe", PaystackWebhook: &contracts.PaystackWebhookPayload{}},
		"missing webhook":  {Provider: types.ProviderPaystack},
	} {
		t.Run(name, func(t *testing.T) {
			if err := h.HandleWebhook(context.Background(), amqpDelivery(t, "payment.webhook", payload)); !retry.IsPermanent(err) {
				t.Fatalf("expected a permanent failure, got %v", err)
			}
		})
	}
}

// flutterwaveCharge sends a webhook for a 5,200.50 naira charge. The verification API
// answers with the given status code and body.
func flutterwaveCharge(t *testing.T, txn *models.TransactionModel, edit func(*contracts.FlutterwaveWebhookPayload), code int, body string) (*payoutRepoStub, *busStub, int, error) {
	t.Helper()

	verifications := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifications++
		if r.URL.Path != "/transactions/77/verify" || r.Header.Get("Authorization") != "Bearer flw_test" {
			t.Errorf("unexpected verification request to %s", r.URL.Path)
		}
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	repoStub, bus := &payoutRepoStub{txn: txn}, &busStub{}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{
		FlutterwaveApiUrl:    srv.URL,
		FlutterwaveSecretKey: "flw_test",
	})
	h.httpClient = srv.Client()

	webhook := &contracts.FlutterwaveWebhookPayload{Event: "charge.completed"}
	webhook.Data.ID = 77
	webhook.Data.Status = "successful"
	webhook.Data.Amount = 5200.50
	webhook.Data.ProcessingFee = 72.81
	webhook.Data.TxRef = txn.ID.Hex()
	if edit != nil {
		edit(webhook)
	}

	err := h.HandleWebhook(context.Background(), amqpDelivery(t, "payment.webhook", messaging.PaymentWebhookPayload{
		Provider: types.ProviderFlutterwave, FlutterwaveWebhook: webhook,
	}))
	return repoStub, bus, verifications, err
}

func verification(ref, status string, amount float64) string {
	return fmt.Sprintf(`{"status":"success","data":{"id":77,"tx_ref":%q,"status":%q,"amount":%.2f,"currency":"NGN"}}`, ref, status, amount)
}

func TestHandleWebhook_FlutterwaveRideFareCompletesTrip(t *testing.T) {
	txn := pendingRideFare()
	repoStub, bus, _, err := flutterwaveCharge(t, txn, nil, http.StatusOK, verification(txn.ID.Hex(), "successful", 5200.50))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !slices.Equal(repoStub.updatedTxn, []string{string(types.PaymentStatusSuccess)}) {
		t.Fatalf("transaction statuses = %v, want one success", repoStub.updatedTxn)
	}
	want := messaging.TripUpdateQueuePayload{
		TripID: txn.TripID.Hex(), Rating: 4, RiderComment: "good", DriverTip: 20_050, TransactionFee: 7_281,
	}
	if got := published[messaging.TripUpdateQueuePayload](t, bus, messaging.TripCmdCompleted); got != want {
		t.Fatalf("completion = %+v, want %+v", got, want)
	}
	if msg := published[contracts.WebsocketMessage](t, bus, messaging.AmqpEvent("user."+riderID.Hex())); msg.Type != string(messaging.PaymentEventSuccess) {
		t.Fatalf("rider was sent %q, want %q", msg.Type, messaging.PaymentEventSuccess)
	}
}

func TestHandleWebhook_FlutterwaveUnverifiedChargeFails(t *testing.T) {
	txn := pendingRideFare()
	ref := txn.ID.Hex()

	tests := []struct {
		name string
		code int
		body string
	}{
		{"rejected by the API", http.StatusNotFound, `{"status":"error"}`},
		{"not successful", http.StatusOK, verification(ref, "pending", 5200.50)},
		{"another transaction", http.StatusOK, verification("other", "successful", 5200.50)},
		{"another currency", http.StatusOK, strings.Replace(verification(ref, "successful", 5200.50), "NGN", "GHS", 1)},
		{"smaller amount", http.StatusOK, verification(ref, "successful", 52.01)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoStub, bus, _, err := flutterwaveCharge(t, txn, nil, tt.code, tt.body)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			requireFailedPayment(t, repoStub, bus)
		})
	}
}

func TestHandleWebhook_FlutterwaveFailedChargeSkipsVerification(t *testing.T) {
	repoStub, bus, verifications, err := flutterwaveCharge(t, pendingRideFare(), func(w *contracts.FlutterwaveWebhookPayload) {
		w.Data.Status = "failed"
	}, http.StatusOK, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if verifications != 0 {
		t.Fatal("a failed charge doesn't need to be verified")
	}
	requireFailedPayment(t, repoStub, bus)
}

func TestHandleWebhook_FlutterwaveRetriesWhenVerificationIsUnavailable(t *testing.T) {
	repoStub, bus, _, err := flutterwaveCharge(t, pendingRideFare(), nil, http.StatusBadGateway, "")
	if err == nil || retry.IsPermanent(err) {
		t.Fatalf("expected a retryable error, got %v", err)
	}
	requireUnsettled(t, repoStub, bus)
}

func TestHandleWebhook_FlutterwaveRejectsWebhookThatDoesNotMatch(t *testing.T) {
	for name, edit := range map[string]func(*contracts.FlutterwaveWebhookPayload){
		"different amount": func(w *contracts.FlutterwaveWebhookPayload) { w.Data.Amount = 5200 },
		"different event":  func(w *contracts.FlutterwaveWebhookPayload) { w.Event = "transfer.completed" },
		"no charge ID":     func(w *contracts.FlutterwaveWebhookPayload) { w.Data.ID = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			repoStub, bus, verifications, err := flutterwaveCharge(t, pendingRideFare(), edit, http.StatusOK, "")
			if err == nil {
				t.Fatal("expected the webhook to be rejected")
			}
			if verifications != 0 {
				t.Fatal("the webhook should be rejected before it is verified")
			}
			requireUnsettled(t, repoStub, bus)
		})
	}
}

func TestHandleWebhook_FlutterwaveIgnoresSettledCharge(t *testing.T) {
	txn := pendingRideFare()
	txn.Status = types.PaymentStatusSuccess

	repoStub, bus, verifications, err := flutterwaveCharge(t, txn, nil, http.StatusOK, "")
	if err != nil || verifications != 0 {
		t.Fatalf("expected a repeated webhook to be ignored, got %d verifications and error %v", verifications, err)
	}
	requireUnsettled(t, repoStub, bus)
}

func TestHandleDriverPayout_WaitsWhilePaystackIsUnavailable(t *testing.T) {
	payout := messaging.DriverPayout{DriverID: bson.NewObjectID().Hex(), RecipientCode: "rcp_1", Amount: 500_000}

	t.Run("known outage", func(t *testing.T) {
		repoStub := &payoutRepoStub{}
		h := newPayoutHandler(t, repoStub, &cacheStub{existsN: 1}, "http://unused.invalid")
		if err := h.HandleDriverPayout(context.Background(), payoutDelivery(t, payout)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(repoStub.created) != 0 {
			t.Fatalf("expected no payouts, got %+v", repoStub.created)
		}
	})

	t.Run("cache error", func(t *testing.T) {
		repoStub := &payoutRepoStub{}
		h := newPayoutHandler(t, repoStub, &cacheStub{existsErr: errors.New("timeout")}, "http://unused.invalid")
		if err := h.HandleDriverPayout(context.Background(), payoutDelivery(t, payout)); err == nil {
			t.Fatal("expected the message to be retried")
		}
		if len(repoStub.created) != 0 {
			t.Fatalf("expected no payouts, got %+v", repoStub.created)
		}
	})
}

func TestHandleDriverPayout_SkipsUnpayableDrivers(t *testing.T) {
	repoStub := &payoutRepoStub{}
	h := newPayoutHandler(t, repoStub, &cacheStub{}, "http://unused.invalid")

	if err := h.HandleDriverPayout(context.Background(), payoutDelivery(t,
		messaging.DriverPayout{DriverID: "no-recipient", Amount: 500_000},
		messaging.DriverPayout{DriverID: "no-balance", RecipientCode: "rcp_1"},
		messaging.DriverPayout{DriverID: "only-covers-fee", RecipientCode: "rcp_2", Amount: 1_000},
	)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repoStub.created) != 0 {
		t.Fatalf("expected no payouts, got %+v", repoStub.created)
	}
}

func TestCalculateTransferFee(t *testing.T) {
	h := &PaymentEventsHandler{}

	for amount, want := range map[int64]int64{
		500_000:   1_000,
		500_001:   2_500,
		999_999:   2_500,
		1_000_000: 7_500, // stamp duty starts here
		5_000_000: 7_500,
		5_000_001: 10_000,
	} {
		if got := h.calculateTransferFee(amount); got != want {
			t.Errorf("fee for %d = %d, want %d", amount, got, want)
		}
	}
}
