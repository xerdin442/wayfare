package events

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/api/base"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/types"
)

type publishCall struct {
	Exchange   messaging.AmqpExchange
	RoutingKey messaging.AmqpEvent
	Msg        messaging.AmqpMessage
}

type mockBus struct {
	mu    sync.Mutex
	calls []publishCall
}

func (m *mockBus) PublishMessage(_ context.Context, exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent, msg messaging.AmqpMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, publishCall{Exchange: exchange, RoutingKey: routingKey, Msg: msg})
	return nil
}

func (m *mockBus) ConsumeMessages(context.Context, messaging.AmqpQueue, func(context.Context, amqp.Delivery) error) error {
	return nil
}

func (m *mockBus) published() []publishCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]publishCall(nil), m.calls...)
}

func newTestHandler(t *testing.T) (*GatewayEventsHandler, *mockBus, *redis.Client, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	cache := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cache.Close() })

	bus := &mockBus{}
	cfg := &base.Config{
		Connections: ws.NewHub(),
		Cache:       cache,
		Queue:       bus,
	}

	return NewGatewayEventsHandler(cfg), bus, cache, mr
}

// newDelivery builds the double-wrapped queue message the gateway consumer sees.
func newDelivery(t *testing.T, userID string, msg contracts.WebsocketMessage) (messaging.AmqpDeliveryPayload, []byte) {
	t.Helper()

	inner, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("failed to marshal websocket message: %v", err)
	}

	body, err := json.Marshal(messaging.AmqpMessage{Data: inner})
	if err != nil {
		t.Fatalf("failed to marshal amqp message: %v", err)
	}

	return messaging.AmqpDeliveryPayload{
		RoutingKey: "user." + userID,
		Body:       body,
	}, inner
}

func TestOfflineDriverTripRequestIsReassignedWithDriverID(t *testing.T) {
	handler, bus, _, _ := newTestHandler(t)
	ctx := context.Background()

	delivery, _ := newDelivery(t, "driver-1", contracts.WebsocketMessage{
		Type: string(messaging.DriverEventTripRequest),
		Data: types.Trip{ID: "trip-1", UserID: "rider-1"},
	})

	if err := handler.HandleOutgoingWebsocketMessages(ctx, delivery); err != nil {
		t.Fatalf("handler failed: %v", err)
	}

	calls := bus.published()
	if len(calls) != 1 {
		t.Fatalf("expected one publish, got %d", len(calls))
	}
	if calls[0].Exchange != messaging.ServicesExchange || calls[0].RoutingKey != messaging.TripEventDriverNotAvailable {
		t.Fatalf("unexpected publish %s/%s", calls[0].Exchange, calls[0].RoutingKey)
	}

	var payload messaging.AssignDriverQueuePayload
	if err := json.Unmarshal(calls[0].Msg.Data, &payload); err != nil {
		t.Fatalf("failed to decode assign driver payload: %v", err)
	}
	if payload.DriverID != "driver-1" {
		t.Fatalf("expected unavailable driver to be identified, got %q", payload.DriverID)
	}
	if payload.Trip.ID != "trip-1" {
		t.Fatalf("expected trip to be re-routed, got %q", payload.Trip.ID)
	}
}

func TestOfflineUserNonCriticalMessageIsDropped(t *testing.T) {
	handler, bus, _, _ := newTestHandler(t)
	ctx := context.Background()

	delivery, _ := newDelivery(t, "rider-1", contracts.WebsocketMessage{
		Type: string(messaging.TripEventChatMessage),
		Data: map[string]string{"message": "hello"},
	})

	if err := handler.HandleOutgoingWebsocketMessages(ctx, delivery); err != nil {
		t.Fatalf("expected offline notification to be dropped without error, got %v", err)
	}
	if calls := bus.published(); len(calls) != 0 {
		t.Fatalf("expected no publish for a dropped message, got %d", len(calls))
	}
}

func TestMessageForRemoteUserIsForwardedOverRedis(t *testing.T) {
	handler, bus, cache, _ := newTestHandler(t)
	ctx := context.Background()

	if err := ws.SetPresence(ctx, cache, "driver-1", "connection-1"); err != nil {
		t.Fatalf("failed to set presence: %v", err)
	}

	subscription := cache.Subscribe(ctx, ws.PushChannel)
	t.Cleanup(func() { _ = subscription.Close() })
	if _, err := subscription.Receive(ctx); err != nil {
		t.Fatalf("failed to confirm subscription: %v", err)
	}

	delivery, inner := newDelivery(t, "driver-1", contracts.WebsocketMessage{
		Type: string(messaging.DriverEventTripRequest),
		Data: types.Trip{ID: "trip-1", UserID: "rider-1"},
	})

	if err := handler.HandleOutgoingWebsocketMessages(ctx, delivery); err != nil {
		t.Fatalf("handler failed: %v", err)
	}
	if calls := bus.published(); len(calls) != 0 {
		t.Fatalf("expected no AMQP publish for an online user, got %d", len(calls))
	}

	receiveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	received, err := subscription.ReceiveMessage(receiveCtx)
	if err != nil {
		t.Fatalf("expected a forwarded push: %v", err)
	}

	var push ws.RemotePush
	if err := json.Unmarshal([]byte(received.Payload), &push); err != nil {
		t.Fatalf("failed to decode remote push: %v", err)
	}
	if push.UserID != "driver-1" {
		t.Fatalf("unexpected push user %q", push.UserID)
	}
	if !bytes.Equal(push.Payload, inner) {
		t.Fatalf("forwarded payload changed: got %s want %s", push.Payload, inner)
	}
}
