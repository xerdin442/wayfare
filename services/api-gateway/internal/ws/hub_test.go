package ws

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
)

// newTestClient upgrades a real connection and returns the server-side Client and
// the dialled client-side connection
func newTestClient(t *testing.T) (*Client, *websocket.Conn) {
	t.Helper()

	serverClient := make(chan *Client, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		serverClient <- NewClient(conn, "user-1", types.RoleRider)
	}))
	t.Cleanup(srv.Close)

	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { peer.Close() })

	return <-serverClient, peer
}

func TestClient_ConcurrentSendsAreSerialised(t *testing.T) {
	client, peer := newTestClient(t)
	go client.WritePump()
	defer client.Close(websocket.CloseNormalClosure, "")

	// Many goroutines sending at once must not produce concurrent writes (run with -race)
	const senders, perSender = 8, 5
	var wg sync.WaitGroup
	for range senders {
		wg.Go(func() {
			for range perSender {
				if err := client.Send(map[string]string{"type": "ping"}); err != nil {
					t.Errorf("send failed: %v", err)
				}
			}
		})
	}
	wg.Wait()

	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	for i := range senders * perSender {
		if _, _, err := peer.ReadMessage(); err != nil {
			t.Fatalf("expected %d messages, failed at %d: %v", senders*perSender, i, err)
		}
	}
}

func TestClient_SlowClientIsDisconnected(t *testing.T) {
	client, _ := newTestClient(t)

	// With no writer running, the queue fills and the next send must not block
	for range sendBufferSize {
		if err := client.Send("msg"); err != nil {
			t.Fatalf("unexpected error while filling the queue: %v", err)
		}
	}

	if err := client.Send("one too many"); !errors.Is(err, util.ErrSlowClient) {
		t.Fatalf("expected ErrSlowClient, got %v", err)
	}
	if err := client.Send("after close"); !errors.Is(err, util.ErrClientClosed) {
		t.Fatalf("expected ErrClientClosed after disconnect, got %v", err)
	}
}

func TestClient_CloseSendsCloseCode(t *testing.T) {
	client, peer := newTestClient(t)
	go client.WritePump()

	client.Close(CloseTokenExpired, "access token expired")
	client.Close(CloseTokenExpired, "access token expired") // must be safe to repeat

	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := peer.ReadMessage()
	if !websocket.IsCloseError(err, CloseTokenExpired) {
		t.Fatalf("expected close code %d, got %v", CloseTokenExpired, err)
	}
}

func TestHub_ReplacedConnectionDoesNotUnregisterItsReplacement(t *testing.T) {
	hub := NewHub()
	first := &Client{UserID: "user-1"}
	second := &Client{UserID: "user-1"}

	if previous := hub.Register(first); previous != nil {
		t.Fatal("expected no previous connection")
	}
	if previous := hub.Register(second); previous != first {
		t.Fatal("expected the first connection to be returned as replaced")
	}

	// The replaced connection closing later must leave the new one registered
	if hub.Unregister(first) {
		t.Fatal("expected unregistering the replaced connection to be a no-op")
	}
	if current, ok := hub.Get("user-1"); !ok || current != second {
		t.Fatal("expected the second connection to still be registered")
	}

	if !hub.Unregister(second) {
		t.Fatal("expected the active connection to be unregistered")
	}
	if _, ok := hub.Get("user-1"); ok {
		t.Fatal("expected no connection after unregistering")
	}
}

func TestCountByRoleIncludesEmptyRoles(t *testing.T) {
	hub := NewHub()
	hub.Register(&Client{UserID: "driver-1", Role: types.RoleDriver})
	hub.Register(&Client{UserID: "driver-2", Role: types.RoleDriver})

	counts := hub.countByRole()
	if riders, ok := counts[types.RoleRider]; counts[types.RoleDriver] != 2 || !ok || riders != 0 {
		t.Fatalf("expected 2 drivers and 0 riders, got %v", counts)
	}
}
