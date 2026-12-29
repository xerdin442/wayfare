package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/api/middleware"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/types"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func requireRefused(t *testing.T, resp *http.Response, err error, want int) {
	t.Helper()
	if err == nil || resp == nil || resp.StatusCode != want {
		t.Fatalf("expected the upgrade to be refused with %d, got %v (%v)", want, resp, err)
	}
}

func TestWebsocket_LoggedOutTokenIsRefused(t *testing.T) {
	env := newWSTestEnv(t)
	token := accessToken(t, testRiderID, types.RoleRider, time.Minute)
	env.redis.Set("token_blacklist:"+token, "1")

	_, resp, err := env.dial(t, "/ws/riders", token)
	requireRefused(t, resp, err, http.StatusUnauthorized)
}

func TestWebsocket_ExpiredTokenIsRefused(t *testing.T) {
	env := newWSTestEnv(t)
	_, resp, err := env.dial(t, "/ws/riders", accessToken(t, testRiderID, types.RoleRider, -time.Minute))
	requireRefused(t, resp, err, http.StatusUnauthorized)
}

// Without Redis there's no way to tell whether the token was revoked
func TestWebsocket_NobodyConnectsWhileRevokedTokensCantBeChecked(t *testing.T) {
	env := newWSTestEnv(t)
	env.redis.SetError("redis is down")

	_, resp, err := env.dial(t, "/ws/riders", accessToken(t, testRiderID, types.RoleRider, time.Minute))
	requireRefused(t, resp, err, http.StatusInternalServerError)
}

// URLs end up in the request logs, so a token there must not work
func TestWebsocket_TokenIsReadFromTheHeaderButNeverTheURL(t *testing.T) {
	env := newWSTestEnv(t)
	token := accessToken(t, testRiderID, types.RoleRider, time.Minute)

	_, resp, err := websocket.DefaultDialer.Dial(env.url+"/ws/riders?token="+token+"&access_token="+token+"&user_id="+testRiderID, nil)
	requireRefused(t, resp, err, http.StatusUnauthorized)

	conn, _, err := websocket.DefaultDialer.Dial(env.url+"/ws/riders", http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatalf("expected the Authorization header to work, got %v", err)
	}
	conn.Close()
}

func TestWebsocket_OnlyTheFrontendCanConnectOutsideDevelopment(t *testing.T) {
	env := newWSTestEnv(t)
	env.env.Environment = "production"

	dial := func(origin string) (*http.Response, error) {
		header := http.Header{}
		if origin != "" {
			header.Set("Origin", origin)
		}
		dialer := websocket.Dialer{Subprotocols: []string{middleware.WebsocketAuthProtocol, accessToken(t, testRiderID, types.RoleRider, time.Minute)}}
		conn, resp, err := dialer.Dial(env.url+"/ws/riders", header)
		if conn != nil {
			conn.Close()
		}
		return resp, err
	}

	for _, origin := range []string{"https://wayfare.app", "https://www.wayfare.app"} {
		if _, err := dial(origin); err != nil {
			t.Fatalf("expected %s to connect, got %v", origin, err)
		}
	}
	for _, origin := range []string{"", "http://wayfare.app", "https://wayfare.app.evil.com", "https://evil.com"} {
		resp, err := dial(origin)
		requireRefused(t, resp, err, http.StatusForbidden)
	}
}

func TestWebsocket_DisconnectingClearsPresenceAndTakesTheDriverOffline(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testDriverID, types.RoleDriver)

	online := env.waitForPublish(t, messaging.DriverCmdDetailsUpdate, 1)[0]
	if !strings.Contains(string(online), `"online"`) || !env.redis.Exists(ws.PresenceKey(testDriverID)) {
		t.Fatalf("expected the driver to be online with presence recorded, got %s", online)
	}

	conn.Close()
	offline := env.waitForPublish(t, messaging.DriverCmdDetailsUpdate, 2)[1]
	if !strings.Contains(string(offline), `"offline"`) {
		t.Fatalf("expected the driver to go offline, got %s", offline)
	}
	if _, ok := env.hub.Get(testDriverID); ok || env.redis.Exists(ws.PresenceKey(testDriverID)) {
		t.Fatal("expected the connection and its presence to be cleared")
	}
}

func TestWebsocket_RidersHaveNoDriverStatus(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testRiderID, types.RoleRider)
	eventually(t, "presence", func() bool { return env.redis.Exists(ws.PresenceKey(testRiderID)) })

	conn.Close()
	eventually(t, "presence to clear", func() bool { return !env.redis.Exists(ws.PresenceKey(testRiderID)) })
	if calls := env.allPublished(); len(calls) != 0 {
		t.Fatalf("expected nothing to be published for a rider, got %+v", calls)
	}
}

func TestWebsocket_OversizedMessageClosesTheConnection(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testRiderID, types.RoleRider)

	send(t, conn, string(messaging.TripEventChatMessage), map[string]string{"message": strings.Repeat("a", 9<<10)})
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected the connection to be closed")
	}
	eventually(t, "the connection to be removed", func() bool { _, ok := env.hub.Get(testRiderID); return !ok })
}

func TestWebsocket_PublishFailureKeepsTheConnectionOpen(t *testing.T) {
	env := newWSTestEnv(t)
	env.bus.publishFn = func(context.Context, messaging.AmqpExchange, messaging.AmqpEvent, messaging.AmqpMessage) error {
		return errors.New("channel closed by rabbitmq")
	}
	conn := env.connect(t, testDriverID, types.RoleDriver)

	for range 2 {
		message, _ := env.act(t, conn, messaging.DriverCmdStartTrip, map[string]any{"trip": map[string]string{"id": testTripID}})
		if !strings.Contains(message, genericError) || strings.Contains(message, "rabbitmq") {
			t.Fatalf("expected a generic error, got %q", message)
		}
	}
}

// Replies to the user's own messages and events pushed by other services share one
// socket. Run with -race: writing both at once used to panic the gateway.
func TestWebsocket_PushesAndRepliesShareTheSocketSafely(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testRiderID, types.RoleRider)

	var client *ws.Client
	eventually(t, "the connection to be registered", func() (ok bool) { client, ok = env.hub.Get(testRiderID); return ok })

	// Below the send buffer, so a slow test machine isn't mistaken for a slow client
	const pushers, perPusher, replies = 4, 8, 20
	var wg sync.WaitGroup
	for range pushers {
		wg.Go(func() {
			for range perPusher {
				if err := client.Send(contracts.WebsocketMessage{Type: "push"}); err != nil {
					t.Errorf("push failed: %v", err)
				}
			}
		})
	}
	for range replies {
		send(t, conn, "unknown", nil)
	}
	wg.Wait()

	got := map[string]int{}
	for range pushers*perPusher + replies {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg contracts.WebsocketMessage
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("connection failed after %v: %v", got, err)
		}
		got[msg.Type]++
	}
	if got["push"] != pushers*perPusher || got[contracts.WebsocketErrorType] != replies {
		t.Fatalf("expected every push and reply, got %v", got)
	}
}
