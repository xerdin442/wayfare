package events

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gorilla/websocket"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/api/base"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/retry"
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

// connect opens a WebSocket held by this replica and returns the user's end of it.
func connect(t *testing.T, handler *GatewayEventsHandler, userID string) *websocket.Conn {
	t.Helper()

	registered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		client := ws.NewClient(conn, userID, types.RoleRider)
		handler.cfg.Connections.Register(client)
		close(registered)
		client.WritePump()
	}))
	t.Cleanup(srv.Close)

	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = peer.Close() })

	select {
	case <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("connection was not registered")
	}
	t.Cleanup(func() {
		if client, ok := handler.cfg.Connections.Get(userID); ok {
			client.Close(websocket.CloseNormalClosure, "")
		}
	})
	return peer
}

func requireMessage(t *testing.T, peer *websocket.Conn, want messaging.AmqpEvent) {
	t.Helper()

	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg contracts.WebsocketMessage
	if err := peer.ReadJSON(&msg); err != nil {
		t.Fatalf("expected %s: %v", want, err)
	}
	if msg.Type != string(want) {
		t.Fatalf("user received %q, want %q", msg.Type, want)
	}
}

func TestMessageForLocalUserIsDeliveredDirectly(t *testing.T) {
	handler, bus, _, _ := newTestHandler(t)
	peer := connect(t, handler, "rider-1")

	delivery, _ := newDelivery(t, "rider-1", contracts.WebsocketMessage{Type: string(messaging.TripCmdStarted)})
	if err := handler.HandleOutgoingWebsocketMessages(context.Background(), delivery); err != nil {
		t.Fatalf("handler failed: %v", err)
	}

	requireMessage(t, peer, messaging.TripCmdStarted)
	if calls := bus.published(); len(calls) != 0 {
		t.Fatalf("expected no publish for a connected user, got %+v", calls)
	}
}

func TestDriverAssignedToOfflineRiderAbortsTripAndFreesDriver(t *testing.T) {
	handler, bus, _, _ := newTestHandler(t)

	delivery, _ := newDelivery(t, "rider-1", contracts.WebsocketMessage{
		Type: string(messaging.TripEventDriverAssigned),
		Data: contracts.DriverAssignedResponse{Driver: types.Driver{ID: "driver-1"}, Trip: types.Trip{ID: "trip-1"}},
	})
	if err := handler.HandleOutgoingWebsocketMessages(context.Background(), delivery); err != nil {
		t.Fatalf("handler failed: %v", err)
	}

	calls := bus.published()
	var keys []string
	for _, call := range calls {
		keys = append(keys, string(call.Exchange)+"/"+string(call.RoutingKey))
	}
	want := []string{
		string(messaging.ServicesExchange) + "/" + string(messaging.TripCmdAborted),
		string(messaging.GatewayExchange) + "/user.driver-1",
		string(messaging.ServicesExchange) + "/" + string(messaging.DriverCmdDetailsUpdate),
		string(messaging.AnalyticsExchange) + "/" + string(messaging.AnalyticsEventUpdate),
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("published %v, want %v", keys, want)
	}

	var trip messaging.TripUpdateQueuePayload
	if err := json.Unmarshal(calls[0].Msg.Data, &trip); err != nil || trip.TripID != "trip-1" {
		t.Fatalf("unexpected trip update %+v (err: %v)", trip, err)
	}
	var notice contracts.WebsocketMessage
	if err := json.Unmarshal(calls[1].Msg.Data, &notice); err != nil || notice.Type != string(messaging.TripCmdAborted) {
		t.Fatalf("unexpected driver message %+v (err: %v)", notice, err)
	}
	var driver messaging.DriverUpdateQueuePayload
	if err := json.Unmarshal(calls[2].Msg.Data, &driver); err != nil {
		t.Fatalf("failed to decode driver update: %v", err)
	}
	if driver != (messaging.DriverUpdateQueuePayload{DriverID: "driver-1", Status: types.DriverStatusOnline}) {
		t.Fatalf("unexpected driver update %+v", driver)
	}
}

func TestMalformedOutgoingMessageIsPermanent(t *testing.T) {
	handler, _, _, _ := newTestHandler(t)

	badPayload, err := json.Marshal(messaging.AmqpMessage{Data: []byte("not json")})
	if err != nil {
		t.Fatalf("failed to marshal message: %v", err)
	}
	for name, body := range map[string][]byte{"bad envelope": []byte("not json"), "bad payload": badPayload} {
		t.Run(name, func(t *testing.T) {
			err := handler.HandleOutgoingWebsocketMessages(context.Background(),
				messaging.AmqpDeliveryPayload{RoutingKey: "user.rider-1", Body: body})
			if !retry.IsPermanent(err) {
				t.Fatalf("expected a permanent failure, got %v", err)
			}
		})
	}
}

func TestPushSubscriberDeliversForwardedMessages(t *testing.T) {
	handler, _, _, mr := newTestHandler(t)
	peer := connect(t, handler, "rider-1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- handler.StartPushSubscriber(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for mr.PubSubNumSub(ws.PushChannel)[ws.PushChannel] == 0 {
		if time.Now().After(deadline) {
			t.Fatal("subscriber did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Messages it can't deliver must not stop the ones after them
	mr.Publish(ws.PushChannel, "not json")
	for _, push := range []ws.RemotePush{
		{UserID: "someone-else", Payload: json.RawMessage(`{"type":"trip.cmd.cancelled"}`)},
		{UserID: "rider-1", Payload: json.RawMessage(`{"type":"trip.cmd.started"}`)},
	} {
		data, err := json.Marshal(push)
		if err != nil {
			t.Fatalf("failed to marshal push: %v", err)
		}
		mr.Publish(ws.PushChannel, string(data))
	}
	requireMessage(t, peer, messaging.TripCmdStarted)

	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("subscriber stopped with an error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber did not stop with its context")
	}
}
