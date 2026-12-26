package events

import (
	"context"
	"encoding/json"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	repo "github.com/xerdin442/wayfare/services/driver/internal/infra/repository"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/retry"
	"github.com/xerdin442/wayfare/shared/types"
)

type stubDriverRepo struct {
	getByID     func(ctx context.Context, id string) (*models.DriverModel, error)
	getEligible func(ctx context.Context, ids []string, slug types.CarPackage) ([]string, error)
	update      func(ctx context.Context, id string, data *repo.DriverUpdateData) error
	reset       func(ctx context.Context, recipientCode string) error
	confirm     func(ctx context.Context, c *repo.PayoutConfirmation) error
	restore     func(ctx context.Context, p *repo.PayoutReversal) error
}

func (s *stubDriverRepo) RestorePayout(ctx context.Context, p *repo.PayoutReversal) error {
	if s.restore == nil {
		panic("unexpected RestorePayout")
	}
	return s.restore(ctx, p)
}

func (s *stubDriverRepo) ConfirmPayout(ctx context.Context, c *repo.PayoutConfirmation) error {
	if s.confirm == nil {
		panic("unexpected ConfirmPayout")
	}
	return s.confirm(ctx, c)
}

func (s *stubDriverRepo) GetDriverByID(ctx context.Context, id string) (*models.DriverModel, error) {
	if s.getByID == nil {
		panic("unexpected GetDriverByID")
	}
	return s.getByID(ctx, id)
}

func (s *stubDriverRepo) GetEligibleDriverIDs(ctx context.Context, ids []string, slug types.CarPackage) ([]string, error) {
	if s.getEligible == nil {
		panic("unexpected GetEligibleDriverIDs")
	}
	return s.getEligible(ctx, ids, slug)
}

func (s *stubDriverRepo) UpdateDriverDetails(ctx context.Context, id string, data *repo.DriverUpdateData) error {
	if s.update == nil {
		panic("unexpected UpdateDriverDetails")
	}
	return s.update(ctx, id, data)
}

func (s *stubDriverRepo) ResetPendingPayout(ctx context.Context, recipientCode string) error {
	if s.reset == nil {
		panic("unexpected ResetPendingPayout")
	}
	return s.reset(ctx, recipientCode)
}

type stubBus struct {
	publish func(ctx context.Context, exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent, msg messaging.AmqpMessage) error
}

func (b *stubBus) PublishMessage(ctx context.Context, exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent, msg messaging.AmqpMessage) error {
	if b.publish == nil {
		panic("unexpected PublishMessage")
	}
	return b.publish(ctx, exchange, routingKey, msg)
}

func (b *stubBus) ConsumeMessages(context.Context, messaging.AmqpQueue, func(context.Context, amqp.Delivery) error) error {
	return nil
}

func driverUpdateDelivery(t *testing.T, payload messaging.DriverUpdateQueuePayload) messaging.AmqpDeliveryPayload {
	t.Helper()

	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("failed to marshal payload: %v", err)
	}
	body, err := json.Marshal(messaging.AmqpMessage{Data: data})
	if err != nil {
		t.Fatalf("failed to marshal message: %v", err)
	}

	return messaging.AmqpDeliveryPayload{
		RoutingKey: string(messaging.DriverCmdDetailsUpdate),
		Body:       body,
	}
}

func TestSplitForTier(t *testing.T) {
	cases := map[string]struct {
		tier types.DriverTier
		want int64
	}{
		"gold":    {tier: types.TierGold, want: 8500},
		"silver":  {tier: types.TierSilver, want: 7500},
		"bronze":  {tier: types.TierBronze, want: 7000},
		"unknown": {tier: types.DriverTier("unknown"), want: 7000},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := splitForTier(10000, tc.tier); got != tc.want {
				t.Fatalf("expected split %d, got %d", tc.want, got)
			}
		})
	}
}

func TestCalculateDriverDeltas(t *testing.T) {
	t.Run("card credits split and tip", func(t *testing.T) {
		deltas := calculateDriverDeltas(messaging.DriverUpdateQueuePayload{
			RideFare:       10000,
			Tip:            500,
			BalanceUpdate:  true,
			TransactionFee: 200,
		}, 8500)

		if deltas.balanceDelta != 9000 {
			t.Fatalf("expected balance delta 9000, got %d", deltas.balanceDelta)
		}
		if deltas.returnsDelta != 0 {
			t.Fatalf("expected no returns delta, got %d", deltas.returnsDelta)
		}
		if deltas.platformSplit != 1300 {
			t.Fatalf("expected platform split 1300, got %d", deltas.platformSplit)
		}
		if !deltas.recordAnalytics {
			t.Fatal("expected analytics to be recorded")
		}
	})

	t.Run("cash owes only platform commission", func(t *testing.T) {
		deltas := calculateDriverDeltas(messaging.DriverUpdateQueuePayload{
			RideFare:             10000,
			Tip:                  500,
			PendingReturnsUpdate: true,
		}, 8500)

		if deltas.balanceDelta != 0 {
			t.Fatalf("expected no balance delta, got %d", deltas.balanceDelta)
		}
		if deltas.returnsDelta != 1500 {
			t.Fatalf("expected returns delta 1500, got %d", deltas.returnsDelta)
		}
		if deltas.platformSplit != 1500 {
			t.Fatalf("expected platform split 1500, got %d", deltas.platformSplit)
		}
	})

	t.Run("status-only has no money movement", func(t *testing.T) {
		deltas := calculateDriverDeltas(messaging.DriverUpdateQueuePayload{
			Status: types.DriverStatusOnline,
		}, 0)

		if deltas.balanceDelta != 0 || deltas.returnsDelta != 0 {
			t.Fatalf("expected no deltas, got balance=%d returns=%d", deltas.balanceDelta, deltas.returnsDelta)
		}
		if deltas.recordAnalytics {
			t.Fatal("status-only updates must not record fare analytics")
		}
	})
}

func TestHandleDriverUpdateConfirmsPayoutAmount(t *testing.T) {
	var got *repo.PayoutConfirmation
	h := &DriverEventsHandler{
		// No reset function: a confirmation with an amount must not zero the payout.
		repo: &stubDriverRepo{
			confirm: func(_ context.Context, c *repo.PayoutConfirmation) error {
				got = c
				return nil
			},
		},
	}

	seq := int64(2)
	if err := h.HandleDriverUpdate(context.Background(), driverUpdateDelivery(t, messaging.DriverUpdateQueuePayload{
		DriverID:      "driver-1",
		RecipientCode: "RCP_123",
		PayoutAmount:  500000,
		PayoutSeq:     &seq,
	})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got == nil || got.DriverID != "driver-1" || got.RecipientCode != "RCP_123" || got.Amount != 500000 || got.PayoutSeq == nil || *got.PayoutSeq != 2 {
		t.Fatalf("unexpected confirmation: %+v", got)
	}
}

func TestHandlePayoutReversal(t *testing.T) {
	var got *repo.PayoutReversal
	h := &DriverEventsHandler{repo: &stubDriverRepo{
		restore: func(_ context.Context, p *repo.PayoutReversal) error {
			got = p
			return nil
		},
	}}

	deliver := func(payload messaging.PayoutReversalPayload) error {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("failed to marshal payload: %v", err)
		}
		body, err := json.Marshal(messaging.AmqpMessage{Data: data})
		if err != nil {
			t.Fatalf("failed to marshal message: %v", err)
		}
		return h.HandlePayoutReversal(context.Background(), messaging.AmqpDeliveryPayload{Body: body})
	}

	if err := deliver(messaging.PayoutReversalPayload{DriverID: "driver-1", RecipientCode: "RCP", Amount: 500, Reference: "txn"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := (repo.PayoutReversal{DriverID: "driver-1", RecipientCode: "RCP", Amount: 500, Reference: "txn"}); got == nil || *got != want {
		t.Fatalf("expected %+v, got %+v", want, got)
	}

	// Without a reference a repeated message would credit the driver twice
	if err := deliver(messaging.PayoutReversalPayload{DriverID: "driver-1", Amount: 500}); !retry.IsPermanent(err) {
		t.Fatalf("expected a permanent error, got %v", err)
	}
}

func TestHandleDriverUpdatePayoutResetDoesNotNeedDriverID(t *testing.T) {
	var recipient string
	h := &DriverEventsHandler{
		repo: &stubDriverRepo{
			reset: func(_ context.Context, code string) error {
				recipient = code
				return nil
			},
		},
	}

	if err := h.HandleDriverUpdate(context.Background(), driverUpdateDelivery(t, messaging.DriverUpdateQueuePayload{
		RecipientCode: "RCP_123",
	})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if recipient != "RCP_123" {
		t.Fatalf("expected payout reset for RCP_123, got %q", recipient)
	}
}

func TestHandleDriverUpdateStatusOnlySkipsDriverLookupAndAnalytics(t *testing.T) {
	var update *repo.DriverUpdateData
	h := &DriverEventsHandler{
		repo: &stubDriverRepo{
			update: func(_ context.Context, id string, data *repo.DriverUpdateData) error {
				if id != "driver-1" {
					t.Fatalf("unexpected driver id: %s", id)
				}
				update = data
				return nil
			},
		},
		// No publish function: a status-only update must not publish analytics.
		bus: &stubBus{},
	}

	if err := h.HandleDriverUpdate(context.Background(), driverUpdateDelivery(t, messaging.DriverUpdateQueuePayload{
		DriverID: "driver-1",
		Status:   types.DriverStatusOnline,
	})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if update == nil {
		t.Fatal("expected the driver status to be updated")
	}
	if update.Status != types.DriverStatusOnline {
		t.Fatalf("expected online status, got %q", update.Status)
	}
	if update.BalanceDelta != 0 || update.ReturnsDelta != 0 {
		t.Fatalf("status update moved money: balance=%d returns=%d", update.BalanceDelta, update.ReturnsDelta)
	}
}

func TestHandleDriverUpdateCardCreditsSplitAndTip(t *testing.T) {
	var update *repo.DriverUpdateData
	var event *models.TripEventModel

	h := &DriverEventsHandler{
		repo: &stubDriverRepo{
			getByID: func(_ context.Context, id string) (*models.DriverModel, error) {
				if id != "driver-1" {
					t.Fatalf("unexpected driver id: %s", id)
				}
				return &models.DriverModel{Tier: types.TierGold}, nil
			},
			update: func(_ context.Context, _ string, data *repo.DriverUpdateData) error {
				update = data
				return nil
			},
		},
		bus: &stubBus{publish: func(_ context.Context, exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent, msg messaging.AmqpMessage) error {
			if exchange != messaging.AnalyticsExchange || routingKey != messaging.AnalyticsEventUpdate {
				t.Fatalf("unexpected publish %s/%s", exchange, routingKey)
			}
			var payload messaging.AnalyticsQueuePayload
			if err := json.Unmarshal(msg.Data, &payload); err != nil {
				t.Fatalf("failed to decode analytics payload: %v", err)
			}
			event = payload.Event
			return nil
		}},
	}

	if err := h.HandleDriverUpdate(context.Background(), driverUpdateDelivery(t, messaging.DriverUpdateQueuePayload{
		DriverID:       "driver-1",
		RideFare:       10000,
		Tip:            500,
		BalanceUpdate:  true,
		TransactionFee: 200,
	})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if update == nil || update.BalanceDelta != 9000 {
		t.Fatalf("expected balance delta 9000, got %+v", update)
	}
	if update.ReturnsDelta != 0 {
		t.Fatalf("expected no returns delta, got %d", update.ReturnsDelta)
	}
	if event == nil {
		t.Fatal("expected an analytics event")
	}
	if event.DriverSplit.String() != "85" || event.PlatformSplit.String() != "13" {
		t.Fatalf("unexpected analytics split: driver=%s platform=%s", event.DriverSplit, event.PlatformSplit)
	}
}

func TestHandleDriverUpdateCashRecordsOnlyCommission(t *testing.T) {
	var update *repo.DriverUpdateData
	var event *models.TripEventModel

	h := &DriverEventsHandler{
		repo: &stubDriverRepo{
			getByID: func(_ context.Context, id string) (*models.DriverModel, error) {
				if id != "driver-1" {
					t.Fatalf("unexpected driver id: %s", id)
				}
				return &models.DriverModel{Tier: types.TierGold}, nil
			},
			update: func(_ context.Context, _ string, data *repo.DriverUpdateData) error {
				update = data
				return nil
			},
		},
		bus: &stubBus{publish: func(_ context.Context, _ messaging.AmqpExchange, _ messaging.AmqpEvent, msg messaging.AmqpMessage) error {
			var payload messaging.AnalyticsQueuePayload
			if err := json.Unmarshal(msg.Data, &payload); err != nil {
				t.Fatalf("failed to decode analytics payload: %v", err)
			}
			event = payload.Event
			return nil
		}},
	}

	if err := h.HandleDriverUpdate(context.Background(), driverUpdateDelivery(t, messaging.DriverUpdateQueuePayload{
		DriverID:             "driver-1",
		RideFare:             10000,
		Tip:                  500,
		PendingReturnsUpdate: true,
	})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if update == nil || update.ReturnsDelta != 1500 {
		t.Fatalf("expected returns delta 1500, got %+v", update)
	}
	if update.BalanceDelta != 0 {
		t.Fatalf("expected no balance delta, got %d", update.BalanceDelta)
	}
	if event == nil {
		t.Fatal("expected an analytics event")
	}
	if event.DriverSplit.String() != "85" || event.PlatformSplit.String() != "15" {
		t.Fatalf("unexpected analytics split: driver=%s platform=%s", event.DriverSplit, event.PlatformSplit)
	}
}

func TestHandleDriverUpdateClearsOutstandingReturns(t *testing.T) {
	var got *repo.DriverUpdateData
	h := NewDriverEventsHandler(&stubDriverRepo{
		update: func(_ context.Context, id string, data *repo.DriverUpdateData) error {
			if id != "driver-1" {
				t.Fatalf("updated driver %q", id)
			}
			got = data
			return nil
		},
	}, &stubBus{}, nil)

	if err := h.HandleDriverUpdate(context.Background(), driverUpdateDelivery(t, messaging.DriverUpdateQueuePayload{
		DriverID: "driver-1", OutstandingReturnsReset: true,
	})); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := (repo.DriverUpdateData{OutstandingReturnsReset: true}); got == nil || *got != want {
		t.Fatalf("update = %+v, want %+v", got, want)
	}
}

func TestHandleDriverUpdateRejectsMissingDriver(t *testing.T) {
	h := NewDriverEventsHandler(&stubDriverRepo{}, &stubBus{}, nil)

	if err := h.HandleDriverUpdate(context.Background(), driverUpdateDelivery(t, messaging.DriverUpdateQueuePayload{
		Status: types.DriverStatusOnline,
	})); err == nil {
		t.Fatal("expected an update without a driver to fail")
	}
}
