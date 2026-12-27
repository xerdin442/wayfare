package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	repo "github.com/xerdin442/wayfare/services/trip/internal/infra/repository"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/retry"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestBuildTripUpdateStateMachine(t *testing.T) {
	cases := []struct {
		name        string
		event       messaging.AmqpEvent
		wantStatus  types.TripStatus
		wantAllowed []types.TripStatus
		completed   bool
	}{
		{"no drivers", messaging.TripEventNoDriversFound, types.TripStatusAborted, []types.TripStatus{types.TripStatusSearching}, false},
		{"aborted", messaging.TripCmdAborted, types.TripStatusAborted, []types.TripStatus{types.TripStatusSearching, types.TripStatusMatched}, false},
		{"assigned", messaging.TripEventDriverAssigned, types.TripStatusMatched, []types.TripStatus{types.TripStatusSearching}, false},
		{"started", messaging.TripCmdStarted, types.TripStatusActive, []types.TripStatus{types.TripStatusMatched}, false},
		{"ended", messaging.DriverCmdEndTrip, types.TripStatusAwaitingPayment, []types.TripStatus{types.TripStatusActive}, false},
		{"cancelled", messaging.TripCmdCancelled, types.TripStatusCancelled, []types.TripStatus{types.TripStatusSearching, types.TripStatusMatched}, false},
		{"completed", messaging.TripCmdCompleted, types.TripStatusCompleted, []types.TripStatus{types.TripStatusAwaitingPayment}, true},
		{"rated", messaging.TripCmdRated, "", []types.TripStatus{types.TripStatusCompleted}, false},
	}

	payload := &messaging.TripUpdateQueuePayload{TripID: "trip-1", Rating: 5}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			update, completed, err := buildTripUpdate(tc.event, payload)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if completed != tc.completed {
				t.Fatalf("completed = %v, want %v", completed, tc.completed)
			}
			if update.NewStatus != tc.wantStatus {
				t.Fatalf("status = %q, want %q", update.NewStatus, tc.wantStatus)
			}
			if !reflect.DeepEqual(update.AllowedFrom, tc.wantAllowed) {
				t.Fatalf("allowed from = %v, want %v", update.AllowedFrom, tc.wantAllowed)
			}
		})
	}
}

func TestBuildTripUpdateRejectsInvalidRating(t *testing.T) {
	for _, rating := range []int64{-1, 0, 6} {
		_, _, err := buildTripUpdate(messaging.TripCmdRated, &messaging.TripUpdateQueuePayload{TripID: "trip-1", Rating: rating})
		if err == nil {
			t.Fatalf("expected rating %d to be rejected", rating)
		}
	}
}

func TestBuildTripUpdateRejectsUnknownEvent(t *testing.T) {
	_, _, err := buildTripUpdate(messaging.AmqpEvent("trip.event.unknown"), &messaging.TripUpdateQueuePayload{TripID: "trip-1"})
	if err == nil {
		t.Fatal("expected an unknown event to be rejected")
	}
}

type stubTripRepo struct {
	trip    *models.TripModel
	applied bool
	err     error
	updates []*repo.TripUpdateData
	cleared int
}

// UpdateTrip stores the credit and reports repeats as not applied, like the real repository.
func (s *stubTripRepo) UpdateTrip(_ context.Context, _ string, data *repo.TripUpdateData) (*models.TripModel, bool, error) {
	s.updates = append(s.updates, data)
	if s.err != nil {
		return s.trip, false, s.err
	}
	applied := s.applied
	if applied && data.DriverCredit != nil {
		s.trip.DriverCredit = data.DriverCredit
		s.applied = false
	}
	trip := *s.trip
	return &trip, applied, nil
}

func (s *stubTripRepo) ClearDriverCredit(context.Context, string) error {
	s.cleared++
	s.trip.DriverCredit = nil
	return nil
}

type stubBus struct {
	failKey  string   // the next message with this key fails to publish
	keys     []string // exchange and routing key of each message
	messages []messaging.AmqpMessage
}

func (b *stubBus) PublishMessage(_ context.Context, exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent, msg messaging.AmqpMessage) error {
	key := busKey(exchange, routingKey)
	if key == b.failKey {
		b.failKey = ""
		return errors.New("broker unavailable")
	}
	b.keys = append(b.keys, key)
	b.messages = append(b.messages, msg)
	return nil
}

func (b *stubBus) ConsumeMessages(context.Context, messaging.AmqpQueue, func(context.Context, amqp.Delivery) error) error {
	return nil
}

func busKey(exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent) string {
	return string(exchange) + "/" + string(routingKey)
}

var (
	driverUpdateKey = busKey(messaging.ServicesExchange, messaging.DriverCmdDetailsUpdate)
	analyticsKey    = busKey(messaging.AnalyticsExchange, messaging.AnalyticsEventUpdate)
)

func (b *stubBus) requireKeys(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(b.keys, want) {
		t.Fatalf("published %v, want %v", b.keys, want)
	}
}

func (b *stubBus) decode(t *testing.T, index int, out any) {
	t.Helper()
	if err := json.Unmarshal(b.messages[index].Data, out); err != nil {
		t.Fatalf("failed to decode %s: %v", b.keys[index], err)
	}
}

func tripDelivery(t *testing.T, event messaging.AmqpEvent, payload messaging.TripUpdateQueuePayload) messaging.AmqpDeliveryPayload {
	t.Helper()

	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("failed to marshal payload: %v", err)
	}
	body, err := json.Marshal(messaging.AmqpMessage{Data: data})
	if err != nil {
		t.Fatalf("failed to marshal message: %v", err)
	}
	return messaging.AmqpDeliveryPayload{RoutingKey: string(event), Body: body}
}

func TestHandleTripUpdateCompletionCreditsDriver(t *testing.T) {
	driverID := bson.NewObjectID()

	tests := []struct {
		name    string
		payload messaging.TripUpdateQueuePayload
		want    messaging.DriverUpdateQueuePayload
	}{
		{
			name:    "card",
			payload: messaging.TripUpdateQueuePayload{TripID: "trip-1", Rating: 5, DriverTip: 20_000, TransactionFee: 7_500},
			want: messaging.DriverUpdateQueuePayload{
				DriverID: driverID.Hex(), Status: types.DriverStatusOnline, TripCountUpdate: true, TripID: "trip-1",
				RideFare: 500_000, Tip: 20_000, TransactionFee: 7_500, BalanceUpdate: true,
			},
		},
		{
			name:    "cash",
			payload: messaging.TripUpdateQueuePayload{TripID: "trip-1", CashPayment: true},
			want: messaging.DriverUpdateQueuePayload{
				DriverID: driverID.Hex(), Status: types.DriverStatusOnline, TripCountUpdate: true, TripID: "trip-1",
				RideFare: 500_000, PendingReturnsUpdate: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tripRepo := &stubTripRepo{applied: true, trip: &models.TripModel{
				DriverID: driverID, RideFare: 500_000, Status: types.TripStatusCompleted,
			}}
			bus := &stubBus{}

			err := NewTripEventsHandler(tripRepo, bus).HandleTripUpdate(
				context.Background(), tripDelivery(t, messaging.TripCmdCompleted, tt.payload))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			bus.requireKeys(t,
				driverUpdateKey,
				busKey(messaging.GatewayExchange, messaging.AmqpEvent("user."+driverID.Hex())),
				analyticsKey,
			)
			var got messaging.DriverUpdateQueuePayload
			bus.decode(t, 0, &got)
			if got != tt.want {
				t.Fatalf("driver update = %+v, want %+v", got, tt.want)
			}
			if tripRepo.cleared != 1 || tripRepo.trip.DriverCredit != nil {
				t.Fatal("the credit is still marked as unsent")
			}
		})
	}
}

func TestHandleTripUpdateRepeatedOrOutOfOrderEventHasNoSideEffects(t *testing.T) {
	tests := map[string]error{
		"already processed":  nil,
		"invalid transition": fmt.Errorf("%w: cannot move trip from cancelled", util.ErrInvalidTripTransition),
	}

	for name, repoErr := range tests {
		t.Run(name, func(t *testing.T) {
			tripRepo := &stubTripRepo{err: repoErr, trip: &models.TripModel{DriverID: bson.NewObjectID(), RideFare: 500_000}}
			bus := &stubBus{}

			err := NewTripEventsHandler(tripRepo, bus).HandleTripUpdate(
				context.Background(), tripDelivery(t, messaging.TripCmdCompleted, messaging.TripUpdateQueuePayload{TripID: "trip-1"}))
			if err != nil {
				t.Fatalf("expected the event to be acknowledged, got %v", err)
			}
			bus.requireKeys(t)
		})
	}
}

func TestHandleTripUpdateRetriesDatabaseErrors(t *testing.T) {
	dbErr := errors.New("connection reset")
	bus := &stubBus{}

	err := NewTripEventsHandler(&stubTripRepo{err: dbErr}, bus).HandleTripUpdate(
		context.Background(), tripDelivery(t, messaging.TripCmdCompleted, messaging.TripUpdateQueuePayload{TripID: "trip-1"}))
	if !errors.Is(err, dbErr) || retry.IsPermanent(err) {
		t.Fatalf("expected a retryable database error, got %v", err)
	}
	bus.requireKeys(t)
}

func TestHandleTripUpdateCompletionWithoutDriverOnlyRecordsAnalytics(t *testing.T) {
	tripRepo := &stubTripRepo{applied: true, trip: &models.TripModel{RideFare: 500_000}}
	bus := &stubBus{}

	err := NewTripEventsHandler(tripRepo, bus).HandleTripUpdate(
		context.Background(), tripDelivery(t, messaging.TripCmdCompleted, messaging.TripUpdateQueuePayload{TripID: "trip-1"}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bus.requireKeys(t, analyticsKey)
}

func TestHandleTripUpdateAssignsDriverWithoutCrediting(t *testing.T) {
	driverID := bson.NewObjectID()
	tripRepo := &stubTripRepo{applied: true, trip: &models.TripModel{
		DriverID: driverID, RideFare: 500_000, Status: types.TripStatusMatched,
	}}
	bus := &stubBus{}

	err := NewTripEventsHandler(tripRepo, bus).HandleTripUpdate(
		context.Background(), tripDelivery(t, messaging.TripEventDriverAssigned,
			messaging.TripUpdateQueuePayload{TripID: "trip-1", DriverID: driverID.Hex()}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tripRepo.updates) != 1 || tripRepo.updates[0].DriverID != driverID.Hex() {
		t.Fatalf("expected the driver to be stored on the trip, got %+v", tripRepo.updates)
	}
	bus.requireKeys(t, analyticsKey)
}

func TestHandleTripUpdateRecordsActualDuration(t *testing.T) {
	startedAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tripRepo := &stubTripRepo{applied: true, trip: &models.TripModel{
		StartedAt: startedAt, Status: types.TripStatusAwaitingPayment,
	}}
	bus := &stubBus{}

	err := NewTripEventsHandler(tripRepo, bus).HandleTripUpdate(
		context.Background(), tripDelivery(t, messaging.DriverCmdEndTrip,
			messaging.TripUpdateQueuePayload{TripID: "trip-1", EndedAt: startedAt.Add(25 * time.Minute)}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	bus.requireKeys(t, analyticsKey)
	var got messaging.AnalyticsQueuePayload
	bus.decode(t, 0, &got)
	if got.Event.ActualDurationMins.String() != "25" || got.Event.TripStatus != types.TripStatusAwaitingPayment {
		t.Fatalf("unexpected analytics event: %+v", got.Event)
	}
}

func TestHandleTripUpdateRejectsOutOfRangeRatingBeforeUpdating(t *testing.T) {
	for _, rating := range []int64{-1, 6} {
		tripRepo := &stubTripRepo{}

		err := NewTripEventsHandler(tripRepo, &stubBus{}).HandleTripUpdate(
			context.Background(), tripDelivery(t, messaging.TripCmdCompleted, messaging.TripUpdateQueuePayload{TripID: "trip-1", Rating: rating}))
		if !retry.IsPermanent(err) {
			t.Fatalf("expected rating %d to be a permanent failure, got %v", rating, err)
		}
		if len(tripRepo.updates) != 0 {
			t.Fatalf("rating %d reached the trip: %+v", rating, tripRepo.updates)
		}
	}
}

func TestHandleTripUpdateRetryFinishesInterruptedCompletion(t *testing.T) {
	driverID := bson.NewObjectID()
	driverMessageKey := busKey(messaging.GatewayExchange, messaging.AmqpEvent("user."+driverID.Hex()))

	for _, failKey := range []string{driverUpdateKey, driverMessageKey, analyticsKey} {
		t.Run(failKey, func(t *testing.T) {
			tripRepo := &stubTripRepo{applied: true, trip: &models.TripModel{
				DriverID: driverID, RideFare: 500_000, Status: types.TripStatusCompleted,
			}}
			h := NewTripEventsHandler(tripRepo, &stubBus{failKey: failKey})

			cash := tripDelivery(t, messaging.TripCmdCompleted, messaging.TripUpdateQueuePayload{TripID: "trip-1", CashPayment: true})
			if err := h.HandleTripUpdate(context.Background(), cash); err == nil || retry.IsPermanent(err) {
				t.Fatalf("expected a retryable error, got %v", err)
			}
			if tripRepo.cleared != 0 {
				t.Fatal("the credit was cleared before everything was sent")
			}

			// A card payment that arrives first must not turn the cash trip into a card credit
			bus := &stubBus{}
			h.bus = bus
			card := tripDelivery(t, messaging.TripCmdCompleted, messaging.TripUpdateQueuePayload{TripID: "trip-1", DriverTip: 20_000, TransactionFee: 7_500})
			if err := h.HandleTripUpdate(context.Background(), card); err != nil {
				t.Fatalf("retry failed: %v", err)
			}
			bus.requireKeys(t, driverUpdateKey, driverMessageKey, analyticsKey)

			var got messaging.DriverUpdateQueuePayload
			bus.decode(t, 0, &got)
			if !got.PendingReturnsUpdate || got.BalanceUpdate || got.Tip != 0 || got.TripID != "trip-1" {
				t.Fatalf("expected the stored cash credit, got %+v", got)
			}

			// Once everything is sent, repeats do nothing
			if err := h.HandleTripUpdate(context.Background(), cash); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(bus.keys) != 3 || tripRepo.cleared != 1 {
				t.Fatalf("a repeated completion published %v", bus.keys[3:])
			}
		})
	}
}
