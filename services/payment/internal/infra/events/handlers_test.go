package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
	repo "github.com/xerdin442/wayfare/services/payment/internal/infra/repository"
	"github.com/xerdin442/wayfare/services/payment/internal/secrets"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/types"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type payoutRepoStub struct {
	txn        *models.TransactionModel
	paid       bool
	pending    []*models.TransactionModel
	pendingErr error
	created    []repo.CreateTransactionData
	createdIDs []string
	createErr  error
	createdTxn []repo.CreateTransactionData
	updates    []batchUpdate
	updateErr  error
	updatedTxn []string
	reversed   []string
}

func (s *payoutRepoStub) MarkPayoutReversed(ctx context.Context, txnId string, provider types.PaymentProvider) error {
	s.reversed = append(s.reversed, txnId)
	return nil
}

type batchUpdate struct {
	ids    []string
	status types.PaymentStatus
}

func (s *payoutRepoStub) GetTransactionByID(ctx context.Context, txnId string) (*models.TransactionModel, error) {
	return s.txn, nil
}

func (s *payoutRepoStub) HasSuccessfulTransaction(ctx context.Context, tripId string) (bool, error) {
	return s.paid, nil
}

func (s *payoutRepoStub) CreateTransaction(ctx context.Context, data *repo.CreateTransactionData) (string, error) {
	s.createdTxn = append(s.createdTxn, *data)
	return "txn-created", nil
}

func (s *payoutRepoStub) UpdateTransaction(ctx context.Context, txnId string, status types.PaymentStatus, provider types.PaymentProvider) error {
	s.updatedTxn = append(s.updatedTxn, string(status))
	return nil
}

func (s *payoutRepoStub) CreatePayoutTransactions(ctx context.Context, data []repo.CreateTransactionData) ([]string, error) {
	s.created = append(s.created, data...)
	return s.createdIDs, s.createErr
}

func (s *payoutRepoStub) UpdateBatchTransactions(ctx context.Context, txnIDs []string, status types.PaymentStatus, provider types.PaymentProvider) error {
	s.updates = append(s.updates, batchUpdate{ids: txnIDs, status: status})
	return s.updateErr
}

func (s *payoutRepoStub) GetRecentPayoutTransactions(ctx context.Context, recipientCode string) ([]*models.TransactionModel, error) {
	return nil, nil
}

func (s *payoutRepoStub) GetPendingPayoutTransactions(ctx context.Context, recipientCodes []string) ([]*models.TransactionModel, error) {
	return s.pending, s.pendingErr
}

type cacheStub struct {
	existsN   int64
	existsErr error
	setCalls  []string
	setErr    error
}

func (s *cacheStub) Exists(ctx context.Context, keys ...string) *redis.IntCmd {
	return redis.NewIntResult(s.existsN, s.existsErr)
}

func (s *cacheStub) Set(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.StatusCmd {
	s.setCalls = append(s.setCalls, key)
	return redis.NewStatusResult("OK", s.setErr)
}

type busStub struct {
	failEvent messaging.AmqpEvent // the next message with this event fails to publish
	events    []messaging.AmqpEvent
	messages  []messaging.AmqpMessage
}

func (s *busStub) PublishMessage(ctx context.Context, exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent, msg messaging.AmqpMessage) error {
	if routingKey == s.failEvent {
		s.failEvent = ""
		return errors.New("broker unavailable")
	}
	s.events = append(s.events, routingKey)
	s.messages = append(s.messages, msg)
	return nil
}

func (s *busStub) ConsumeMessages(ctx context.Context, queueName messaging.AmqpQueue, handler func(context.Context, amqp.Delivery) error) error {
	return nil
}

func payoutDelivery(t *testing.T, drivers ...messaging.DriverPayout) messaging.AmqpDeliveryPayload {
	t.Helper()
	data, err := json.Marshal(messaging.DriverPayoutPayload{Drivers: drivers})
	if err != nil {
		t.Fatalf("marshal payout payload: %v", err)
	}
	body, err := json.Marshal(messaging.AmqpMessage{Data: data})
	if err != nil {
		t.Fatalf("marshal amqp message: %v", err)
	}
	return messaging.AmqpDeliveryPayload{RoutingKey: "driver.payout", Body: body}
}

func newPayoutHandler(t *testing.T, repoStub *payoutRepoStub, cache *cacheStub, apiURL string) *PaymentEventsHandler {
	t.Helper()
	h := NewPaymentEventsHandler(repoStub, &busStub{}, cache, &secrets.Secrets{
		PaystackApiUrl:    apiURL,
		PaystackSecretKey: "sk_test",
	})
	h.httpClient = &http.Client{Timeout: 5 * time.Second}
	return h
}

func TestHandleDriverPayout_SkipsInFlightTransfer(t *testing.T) {
	repoStub := &payoutRepoStub{
		pending: []*models.TransactionModel{
			{DriverRecipientCode: "rcp_1", Status: types.PaymentStatusPending},
		},
		createdIDs: []string{"txn-2"},
	}

	captured := make(chan contracts.BulkTransferPayload, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload contracts.BulkTransferPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode bulk transfer: %v", err)
		}
		captured <- payload
		fmt.Fprint(w, `{"status":true,"message":"ok","data":[]}`)
	}))
	defer srv.Close()

	h := newPayoutHandler(t, repoStub, &cacheStub{}, srv.URL)
	err := h.HandleDriverPayout(context.Background(), payoutDelivery(t,
		messaging.DriverPayout{DriverID: "d1", RecipientCode: "rcp_1", Amount: 500000},
		messaging.DriverPayout{DriverID: "d2", RecipientCode: "rcp_2", Amount: 500000},
	))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(repoStub.created) != 1 {
		t.Fatalf("expected only the non-pending driver to be paid, got %d", len(repoStub.created))
	}
	if repoStub.created[0].DriverRecipientCode != "rcp_2" {
		t.Fatalf("expected rcp_2, got %s", repoStub.created[0].DriverRecipientCode)
	}

	payload := <-captured
	if len(payload.Transfers) != 1 || payload.Transfers[0].Reference != "txn-2" {
		t.Fatalf("unexpected transfers: %+v", payload.Transfers)
	}
}

func TestHandleDriverPayout_ClaimedPayoutIsNotSent(t *testing.T) {
	// The repository returns an empty ID for a payout another message has claimed
	repoStub := &payoutRepoStub{createdIDs: []string{"", "txn-2"}}
	captured := make(chan contracts.BulkTransferPayload, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload contracts.BulkTransferPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode bulk transfer: %v", err)
		}
		captured <- payload
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"status":false}`)
	}))
	defer srv.Close()

	h := newPayoutHandler(t, repoStub, &cacheStub{}, srv.URL)
	if err := h.HandleDriverPayout(context.Background(), payoutDelivery(t,
		messaging.DriverPayout{DriverID: "d1", RecipientCode: "rcp_1", Amount: 500000, PayoutSeq: 3},
		messaging.DriverPayout{DriverID: "d2", RecipientCode: "rcp_2", Amount: 500000, PayoutSeq: 4},
	)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	payload := <-captured
	if len(payload.Transfers) != 1 || payload.Transfers[0].Reference != "txn-2" || payload.Transfers[0].Recipient != "rcp_2" {
		t.Fatalf("expected only the unclaimed payout to be sent, got %+v", payload.Transfers)
	}
	if repoStub.created[0].DriverID != "d1" || repoStub.created[0].PayoutSeq != 3 {
		t.Fatalf("expected the claim to identify the payout, got %+v", repoStub.created[0])
	}
	if len(repoStub.updates) != 1 || len(repoStub.updates[0].ids) != 1 || repoStub.updates[0].ids[0] != "txn-2" {
		t.Fatalf("expected only the sent payout to be failed, got %+v", repoStub.updates)
	}
}

func TestHandleDriverPayout_AllClaimedSendsNothing(t *testing.T) {
	repoStub := &payoutRepoStub{createdIDs: []string{""}}
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("expected no request to the provider")
	}))
	defer srv.Close()

	h := newPayoutHandler(t, repoStub, &cacheStub{}, srv.URL)
	if err := h.HandleDriverPayout(context.Background(), payoutDelivery(t,
		messaging.DriverPayout{DriverID: "d1", RecipientCode: "rcp_1", Amount: 500000},
	)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestHandleDriverPayout_4xxMarksFailedAndAcks(t *testing.T) {
	repoStub := &payoutRepoStub{createdIDs: []string{"txn-1"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"status":false,"message":"invalid recipient"}`)
	}))
	defer srv.Close()

	h := newPayoutHandler(t, repoStub, &cacheStub{}, srv.URL)
	err := h.HandleDriverPayout(context.Background(), payoutDelivery(t,
		messaging.DriverPayout{DriverID: "d1", RecipientCode: "rcp_1", Amount: 500000},
	))
	if err != nil {
		t.Fatalf("expected the message to be acknowledged, got %v", err)
	}
	if len(repoStub.updates) != 1 {
		t.Fatalf("expected one batch update, got %d", len(repoStub.updates))
	}
	if repoStub.updates[0].status != types.PaymentStatusFailed {
		t.Fatalf("expected failed, got %s", repoStub.updates[0].status)
	}
	if len(repoStub.updates[0].ids) != 1 || repoStub.updates[0].ids[0] != "txn-1" {
		t.Fatalf("unexpected failed ids: %v", repoStub.updates[0].ids)
	}
}

func TestHandleDriverPayout_PerTransferFailureIsSettled(t *testing.T) {
	repoStub := &payoutRepoStub{createdIDs: []string{"txn-a", "txn-b"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":true,"message":"ok","data":[{"reference":"txn-a","status":"failed"},{"reference":"txn-b","status":"success"}]}`)
	}))
	defer srv.Close()

	h := newPayoutHandler(t, repoStub, &cacheStub{}, srv.URL)
	err := h.HandleDriverPayout(context.Background(), payoutDelivery(t,
		messaging.DriverPayout{DriverID: "d1", RecipientCode: "rcp_1", Amount: 500000},
		messaging.DriverPayout{DriverID: "d2", RecipientCode: "rcp_2", Amount: 500000},
	))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repoStub.updates) != 1 {
		t.Fatalf("expected one batch update, got %d", len(repoStub.updates))
	}
	if len(repoStub.updates[0].ids) != 1 || repoStub.updates[0].ids[0] != "txn-a" {
		t.Fatalf("unexpected failed ids: %v", repoStub.updates[0].ids)
	}
}

func TestHandleDriverPayout_5xxLeavesPayoutsPending(t *testing.T) {
	repoStub := &payoutRepoStub{createdIDs: []string{"txn-1"}}
	cache := &cacheStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	h := newPayoutHandler(t, repoStub, cache, srv.URL)
	err := h.HandleDriverPayout(context.Background(), payoutDelivery(t,
		messaging.DriverPayout{DriverID: "d1", RecipientCode: "rcp_1", Amount: 500000},
	))
	if err != nil {
		t.Fatalf("expected the message to be acknowledged, got %v", err)
	}
	if len(cache.setCalls) != 1 || cache.setCalls[0] != "gateway:paystack:status" {
		t.Fatalf("expected gateway status to be marked unavailable, got %v", cache.setCalls)
	}
	if len(repoStub.updates) != 0 {
		t.Fatalf("expected pending payouts to be left for the webhook, got %+v", repoStub.updates)
	}
}

func amqpDelivery(t *testing.T, routingKey string, payload any) messaging.AmqpDeliveryPayload {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	body, err := json.Marshal(messaging.AmqpMessage{Data: data})
	if err != nil {
		t.Fatalf("marshal amqp message: %v", err)
	}
	return messaging.AmqpDeliveryPayload{RoutingKey: routingKey, Body: body}
}

// published decodes the first message sent with the given routing key.
func published[T any](t *testing.T, bus *busStub, key messaging.AmqpEvent) T {
	t.Helper()
	var out T
	for i, event := range bus.events {
		if event == key {
			if err := json.Unmarshal(bus.messages[i].Data, &out); err != nil {
				t.Fatalf("decode %s payload: %v", key, err)
			}
			return out
		}
	}
	t.Fatalf("expected a %s message, got %v", key, bus.events)
	return out
}

func TestHandleCashPayment_CreatesSettledTransaction(t *testing.T) {
	repoStub := &payoutRepoStub{}
	bus := &busStub{}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

	tripID := bson.NewObjectID().Hex()
	err := h.HandleCashPayment(context.Background(), amqpDelivery(t, "payment.cash",
		messaging.CashPaymentPayload{TripID: tripID, RiderID: "rider-1", Amount: 500000}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(repoStub.createdTxn) != 1 || repoStub.createdTxn[0].Status != types.PaymentStatusSuccess {
		t.Fatalf("expected one settled cash transaction, got %+v", repoStub.createdTxn)
	}
	completion := published[messaging.TripUpdateQueuePayload](t, bus, messaging.TripCmdCompleted)
	if completion.TripID != tripID || !completion.CashPayment {
		t.Fatalf("unexpected completion payload: %+v", completion)
	}
}

func TestHandleCashPayment_SkipsPaidTrip(t *testing.T) {
	repoStub := &payoutRepoStub{paid: true}
	bus := &busStub{}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

	err := h.HandleCashPayment(context.Background(), amqpDelivery(t, "payment.cash",
		messaging.CashPaymentPayload{TripID: bson.NewObjectID().Hex(), RiderID: "rider-1", Amount: 500000}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repoStub.createdTxn) != 0 || len(bus.events) != 0 {
		t.Fatalf("expected a duplicate cash message to be a no-op, got txns %+v events %v", repoStub.createdTxn, bus.events)
	}
}

func paystackDelivery(t *testing.T, raw string) messaging.AmqpDeliveryPayload {
	t.Helper()
	var webhook contracts.PaystackWebhookPayload
	if err := json.Unmarshal([]byte(raw), &webhook); err != nil {
		t.Fatalf("parse webhook: %v", err)
	}
	return amqpDelivery(t, "payment.webhook", messaging.PaymentWebhookPayload{
		Provider:        types.ProviderPaystack,
		PaystackWebhook: &webhook,
	})
}

func TestHandleWebhook_PaystackRideFareCompletesTrip(t *testing.T) {
	tripID := bson.NewObjectID()
	txnID := bson.NewObjectID()

	// Paystack may echo metadata back as an object or as the string it was sent as.
	metadataShapes := map[string]string{
		"object": `{"trip_id":"x","user_id":"rider-1","trip_rating":5,"rider_comment":"great"}`,
		"string": `"{\"trip_id\":\"x\",\"user_id\":\"rider-1\",\"trip_rating\":5,\"rider_comment\":\"great\"}"`,
	}

	for name, metadata := range metadataShapes {
		t.Run(name, func(t *testing.T) {
			repoStub := &payoutRepoStub{txn: &models.TransactionModel{
				ID:             txnID,
				TripID:         tripID,
				Amount:         500000,
				ExpectedAmount: 520000,
				Type:           types.TransactionRideFare,
				Status:         types.PaymentStatusPending,
			}}
			bus := &busStub{}
			h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

			err := h.HandleWebhook(context.Background(), paystackDelivery(t, fmt.Sprintf(
				`{"event":"charge.success","data":{"reference":%q,"status":"success","amount":520000,"fees":7800,"metadata":%s}}`,
				txnID.Hex(), metadata,
			)))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(repoStub.updatedTxn) != 1 || repoStub.updatedTxn[0] != string(types.PaymentStatusSuccess) {
				t.Fatalf("expected the transaction to be settled, got %v", repoStub.updatedTxn)
			}
			completion := published[messaging.TripUpdateQueuePayload](t, bus, messaging.TripCmdCompleted)
			if completion.TripID != tripID.Hex() {
				t.Fatalf("expected the trip ID from the transaction, got %q", completion.TripID)
			}
			if completion.DriverTip != 20000 || completion.TransactionFee != 7800 || completion.Rating != 5 {
				t.Fatalf("unexpected completion payload: %+v", completion)
			}
		})
	}
}

func TestHandleWebhook_PaystackAmountMismatchIsRejected(t *testing.T) {
	txnID := bson.NewObjectID()
	repoStub := &payoutRepoStub{txn: &models.TransactionModel{
		ID:             txnID,
		TripID:         bson.NewObjectID(),
		Amount:         500000,
		ExpectedAmount: 520000,
		Type:           types.TransactionRideFare,
		Status:         types.PaymentStatusPending,
	}}
	h := NewPaymentEventsHandler(repoStub, &busStub{}, &cacheStub{}, &secrets.Secrets{})

	err := h.HandleWebhook(context.Background(), paystackDelivery(t, fmt.Sprintf(
		`{"event":"charge.success","data":{"reference":%q,"status":"success","amount":500000,"metadata":""}}`,
		txnID.Hex(),
	)))
	if err == nil {
		t.Fatal("expected an amount mismatch to be rejected")
	}
	if len(repoStub.updatedTxn) != 0 {
		t.Fatalf("expected no settlement, got %v", repoStub.updatedTxn)
	}
}

func TestHandleWebhook_PaystackTransferSuccessConfirmsPaidAmount(t *testing.T) {
	txnID, driverID, seq := bson.NewObjectID(), bson.NewObjectID(), int64(0)
	repoStub := &payoutRepoStub{txn: &models.TransactionModel{
		ID:                  txnID,
		DriverID:            driverID,
		DriverRecipientCode: "rcp_1",
		TransferFee:         10000,
		PayoutSeq:           &seq,
		Amount:              490000,
		Type:                types.TransactionPayout,
		Status:              types.PaymentStatusPending,
	}}
	bus := &busStub{}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

	err := h.HandleWebhook(context.Background(), paystackDelivery(t, fmt.Sprintf(
		`{"event":"transfer.success","data":{"reference":%q,"status":"success","amount":490000,"recipient":{"recipient_code":"rcp_1"}}}`,
		txnID.Hex(),
	)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	update := published[messaging.DriverUpdateQueuePayload](t, bus, messaging.DriverCmdDetailsUpdate)
	if update.DriverID != driverID.Hex() || update.RecipientCode != "rcp_1" {
		t.Fatalf("expected a confirmation for the paid driver, got %+v", update)
	}
	if update.PayoutAmount != 500000 {
		t.Fatalf("expected the transfer fee to be included in the paid amount, got %d", update.PayoutAmount)
	}
	if update.PayoutSeq == nil || *update.PayoutSeq != 0 {
		t.Fatalf("expected payout_seq 0 to survive the queue, got %v", update.PayoutSeq)
	}
	if len(repoStub.updatedTxn) != 1 || repoStub.updatedTxn[0] != string(types.PaymentStatusSuccess) {
		t.Fatalf("expected the payout to be settled, got %v", repoStub.updatedTxn)
	}
}

func TestHandleWebhook_PaystackTransferReversal(t *testing.T) {
	seq, now := int64(4), time.Now()

	tests := []struct {
		name           string
		status         types.PaymentStatus
		seq            *int64
		reversedAt     *time.Time
		wantConfirm    bool
		wantRestore    bool
		wantTxnUpdated bool
	}{
		{name: "after success", status: types.PaymentStatusSuccess, seq: &seq, wantRestore: true},
		{name: "after success, unnumbered", status: types.PaymentStatusSuccess, wantRestore: true},
		{name: "before the success webhook", status: types.PaymentStatusPending, seq: &seq, wantConfirm: true, wantRestore: true},
		{name: "pending and unnumbered", status: types.PaymentStatusPending, wantTxnUpdated: true},
		{name: "repeated", status: types.PaymentStatusSuccess, seq: &seq, reversedAt: &now},
		{name: "after failure", status: types.PaymentStatusFailed, seq: &seq},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			txnID, driverID := bson.NewObjectID(), bson.NewObjectID()
			repoStub := &payoutRepoStub{txn: &models.TransactionModel{
				ID:                  txnID,
				DriverID:            driverID,
				DriverRecipientCode: "rcp_1",
				Amount:              490000,
				TransferFee:         10000,
				Type:                types.TransactionPayout,
				Status:              tt.status,
				PayoutSeq:           tt.seq,
				ReversedAt:          tt.reversedAt,
			}}
			bus := &busStub{}
			h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{})

			if err := h.HandleWebhook(context.Background(), paystackDelivery(t, fmt.Sprintf(
				`{"event":"transfer.reversed","data":{"reference":%q,"status":"reversed","amount":490000}}`,
				txnID.Hex(),
			))); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got := slices.Contains(bus.events, messaging.DriverCmdDetailsUpdate); got != tt.wantConfirm {
				t.Fatalf("confirmation published: %v, want %v", got, tt.wantConfirm)
			}
			if got := slices.Contains(bus.events, messaging.DriverCmdPayoutReversed); got != tt.wantRestore {
				t.Fatalf("reversal published: %v, want %v", got, tt.wantRestore)
			}
			if got := len(repoStub.reversed) == 1; got != tt.wantRestore {
				t.Fatalf("marked reversed: %v, want %v", got, tt.wantRestore)
			}
			if got := len(repoStub.updatedTxn) == 1; got != tt.wantTxnUpdated {
				t.Fatalf("status updated: %v, want %v", got, tt.wantTxnUpdated)
			}

			if tt.wantRestore {
				want := messaging.PayoutReversalPayload{DriverID: driverID.Hex(), RecipientCode: "rcp_1", Amount: 500000, Reference: txnID.Hex()}
				if got := published[messaging.PayoutReversalPayload](t, bus, messaging.DriverCmdPayoutReversed); got != want {
					t.Fatalf("expected %+v, got %+v", want, got)
				}
			}
		})
	}
}

func TestHandleWebhook_FlutterwaveReturnsWithKoboClearsReturns(t *testing.T) {
	txnID := bson.NewObjectID()
	driverID := bson.NewObjectID()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"status":"success","data":{"id":77,"tx_ref":%q,"status":"successful","amount":1234.56,"currency":"NGN"}}`, txnID.Hex())
	}))
	defer srv.Close()

	repoStub := &payoutRepoStub{txn: &models.TransactionModel{
		ID:             txnID,
		DriverID:       driverID,
		Amount:         123456,
		ExpectedAmount: 123456,
		Type:           types.TransactionReturns,
		Status:         types.PaymentStatusPending,
	}}
	bus := &busStub{}
	h := NewPaymentEventsHandler(repoStub, bus, &cacheStub{}, &secrets.Secrets{
		FlutterwaveApiUrl:    srv.URL,
		FlutterwaveSecretKey: "flw_test",
	})
	h.httpClient = &http.Client{Timeout: 5 * time.Second}

	var webhook contracts.FlutterwaveWebhookPayload
	webhook.Event = "charge.completed"
	webhook.Data.ID = 77
	webhook.Data.Status = "successful"
	webhook.Data.Amount = 1234.56
	webhook.Data.TxRef = txnID.Hex()

	err := h.HandleWebhook(context.Background(), amqpDelivery(t, "payment.webhook", messaging.PaymentWebhookPayload{
		Provider:           types.ProviderFlutterwave,
		FlutterwaveWebhook: &webhook,
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	reset := published[messaging.DriverUpdateQueuePayload](t, bus, messaging.DriverCmdDetailsUpdate)
	if reset.DriverID != driverID.Hex() || !reset.OutstandingReturnsReset {
		t.Fatalf("expected a returns reset for the driver, got %+v", reset)
	}
	published[contracts.WebsocketMessage](t, bus, messaging.AmqpEvent("user."+driverID.Hex()))
	for _, event := range bus.events {
		if event == messaging.TripCmdCompleted {
			t.Fatal("a returns payment must not complete a trip")
		}
	}
}
