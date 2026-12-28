//go:build e2e

package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/types"
)

// call sends a request to the gateway and decodes the "data" field of the response
// into out, when out isn't nil.
func (s *stack) call(method, path string, headers map[string]string, body, out any) {
	s.t.Helper()

	payload, err := json.Marshal(body)
	if err != nil {
		s.t.Fatalf("failed to marshal request: %v", err)
	}
	req, err := http.NewRequest(method, "http://"+s.gateway+path, bytes.NewReader(payload))
	if err != nil {
		s.t.Fatalf("failed to build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatalf("failed to read %s response: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("%s %s returned %d: %s", method, path, resp.StatusCode, raw)
	}
	if out == nil {
		return
	}
	if err := json.Unmarshal(raw, &struct {
		Data any `json:"data"`
	}{Data: out}); err != nil {
		s.t.Fatalf("failed to decode %s response %s: %v", path, raw, err)
	}
}

// paystackWebhook sends a signed event the way Paystack would.
func (s *stack) paystackWebhook(event string, data map[string]any) {
	s.t.Helper()

	body := map[string]any{"event": event, "data": data}
	raw, err := json.Marshal(body)
	if err != nil {
		s.t.Fatalf("failed to marshal webhook: %v", err)
	}
	mac := hmac.New(sha512.New, []byte(paystackSecret))
	mac.Write(raw)

	s.call(http.MethodPost, "/api/v1/payment/callback", map[string]string{
		"x-paystack-signature": hex.EncodeToString(mac.Sum(nil)),
	}, json.RawMessage(raw), nil)
}

// flutterwaveWebhook sends a completed charge the way Flutterwave would.
func (s *stack) flutterwaveWebhook(charge map[string]any) {
	s.t.Helper()

	s.call(http.MethodPost, "/api/v1/payment/callback", map[string]string{"verif-hash": flutterwaveHash},
		map[string]any{"event": "charge.completed", "data": charge, "event.type": "BANK_TRANSFER_TRANSACTION"}, nil)
}

// user is a logged-in rider or driver with an open WebSocket.
type user struct {
	t        *testing.T
	role     types.UserRole
	auth     map[string]string
	conn     *websocket.Conn
	writeMu  sync.Mutex
	messages chan socketMessage
}

type socketMessage struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

func (s *stack) login(role types.UserRole, email string) *user {
	s.t.Helper()

	var session struct {
		Token string `json:"token"`
	}
	s.call(http.MethodPost, "/api/v1/auth/login", map[string]string{"X-User-Role": string(role)},
		contracts.LoginRequest{Email: email, Password: accountPassword}, &session)

	dialer := websocket.Dialer{Subprotocols: []string{"bearer", session.Token}, HandshakeTimeout: 10 * time.Second}
	conn, _, err := dialer.Dial(fmt.Sprintf("ws://%s/ws/%ss", s.gateway, role), nil)
	if err != nil {
		s.t.Fatalf("%s failed to connect: %v", role, err)
	}
	s.t.Cleanup(func() { _ = conn.Close() })

	u := &user{
		t:        s.t,
		role:     role,
		auth:     map[string]string{"Authorization": "Bearer " + session.Token},
		conn:     conn,
		messages: make(chan socketMessage, 64),
	}
	go func() {
		defer close(u.messages)
		for {
			var msg socketMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			u.messages <- msg
		}
	}()
	return u
}

func (u *user) write(event messaging.AmqpEvent, data any) error {
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	return u.conn.WriteJSON(contracts.WebsocketMessage{Type: string(event), Data: data})
}

func (u *user) send(event messaging.AmqpEvent, data any) {
	u.t.Helper()
	if err := u.write(event, data); err != nil {
		u.t.Fatalf("%s failed to send %s: %v", u.role, event, err)
	}
}

// expect waits for the next message, which must be the given event, and decodes its
// data into out, when out isn't nil.
func (u *user) expect(event messaging.AmqpEvent, out any) {
	u.t.Helper()

	select {
	case msg, ok := <-u.messages:
		if !ok {
			u.t.Fatalf("%s disconnected while waiting for %s", u.role, event)
		}
		if msg.Type != string(event) {
			u.t.Fatalf("%s expected %s, got %s %s", u.role, event, msg.Type, msg.Data)
		}
		if out != nil {
			if err := json.Unmarshal(msg.Data, out); err != nil {
				u.t.Fatalf("failed to decode %s: %v", event, err)
			}
		}
	case <-time.After(20 * time.Second):
		u.t.Fatalf("%s did not receive %s", u.role, event)
	}
}
