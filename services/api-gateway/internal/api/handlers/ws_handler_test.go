package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/api/middleware"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/client"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/secrets"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testRiderID  = "rider-1"
	testDriverID = "driver-1"
	testTripID   = "trip-1"
)

// wsTripClient serves trip details from a map; unknown trips are not found.
// When err is set, every call fails with it.
type wsTripClient struct {
	pb.TripServiceClient
	trips map[string]*pb.TripDetailsResponse
	err   error
}

func (m *wsTripClient) GetTripDetails(ctx context.Context, in *pb.TripDetailsRequest, opts ...grpc.CallOption) (*pb.TripDetailsResponse, error) {
	if m.err != nil {
		return nil, m.err
	}
	if trip, ok := m.trips[in.TripId]; ok {
		return trip, nil
	}
	return nil, status.Error(codes.NotFound, "no document found")
}

func (m *wsTripClient) GetRegionBounds(ctx context.Context, in *pb.RegionBoundsRequest, opts ...grpc.CallOption) (*pb.RegionBoundsResponse, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &pb.RegionBoundsResponse{RegionId: "lagos", MinLatitude: in.Pickup.Latitude, MinLongitude: in.Pickup.Longitude}, nil
}

type wsDriverClient struct {
	pb.DriverServiceClient
	err error
}

func (m *wsDriverClient) GetDriverProfile(ctx context.Context, in *pb.GetProfileRequest, opts ...grpc.CallOption) (*pb.DriverProfileResponse, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &pb.DriverProfileResponse{Driver: &pb.Driver{Id: in.UserId, Name: "Verified Driver", CarPlate: "ABC-123"}}, nil
}

type wsTestEnv struct {
	url   string
	bus   *mockBus
	redis *miniredis.Miniredis
	trips map[string]*pb.TripDetailsResponse
	hub   *ws.Hub

	env          *secrets.Secrets
	tripClient   *wsTripClient
	driverClient *wsDriverClient
}

func newWSTestEnv(t *testing.T) *wsTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	// Closed connections still clear their presence, so let them finish before Redis stops
	t.Cleanup(func() {
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if !slices.ContainsFunc(mr.Keys(), func(key string) bool { return strings.HasPrefix(key, ws.PresenceKey("")) }) {
				return
			}
		}
	})
	bus := &mockBus{}
	trips := map[string]*pb.TripDetailsResponse{
		testTripID: {UserId: testRiderID, DriverId: testDriverID, Status: string(types.TripStatusMatched), RideFare: 500000},
	}

	h := buildTestHandler(t, bus)
	h.cfg.Cache = redis.NewClient(&redis.Options{Addr: mr.Addr()})
	h.cfg.Connections = ws.NewHub()
	tripClient := &wsTripClient{trips: trips}
	driverClient := &wsDriverClient{}
	h.cfg.Clients = &client.Registry{Trip: tripClient, Driver: driverClient}
	h.ws = New(h.cfg).ws

	m := middleware.New(h.cfg)
	r := gin.New()
	r.GET("/ws/drivers", m.WebsocketGuard(types.RoleDriver), h.HandleDriversConnection)
	r.GET("/ws/riders", m.WebsocketGuard(types.RoleRider), h.HandleRidersConnection)

	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	return &wsTestEnv{
		url:   "ws" + strings.TrimPrefix(srv.URL, "http"),
		bus:   bus,
		redis: mr,
		trips: trips,
		hub:   h.cfg.Connections,

		env:          h.cfg.Env,
		tripClient:   tripClient,
		driverClient: driverClient,
	}
}

func accessToken(t *testing.T, userId string, role types.UserRole, ttl time.Duration) string {
	t.Helper()

	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, middleware.AllClaims{
		SubjectID: userId,
		Role:      role,
		TokenType: middleware.TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl)),
		},
	}).SignedString([]byte("test-secret-key"))
	if err != nil {
		t.Fatalf("failed to sign token: %v", err)
	}
	return token
}

func (env *wsTestEnv) dial(t *testing.T, path, token string) (*websocket.Conn, *http.Response, error) {
	t.Helper()

	dialer := websocket.Dialer{Subprotocols: []string{middleware.WebsocketAuthProtocol, token}}
	conn, resp, err := dialer.Dial(env.url+path, nil)
	if conn != nil {
		t.Cleanup(func() { conn.Close() })
	}
	return conn, resp, err
}

func (env *wsTestEnv) connect(t *testing.T, userId string, role types.UserRole) *websocket.Conn {
	t.Helper()

	conn, _, err := env.dial(t, "/ws/"+string(role)+"s", accessToken(t, userId, role, time.Minute))
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	return conn
}

func send(t *testing.T, conn *websocket.Conn, msgType string, data any) {
	t.Helper()
	if err := conn.WriteJSON(map[string]any{"type": msgType, "data": data}); err != nil {
		t.Fatalf("write failed: %v", err)
	}
}

// expectError reads the next frame and checks it's an error for the given request type
func expectError(t *testing.T, conn *websocket.Conn, requestType, contains string) {
	t.Helper()

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg struct {
		Type string                           `json:"type"`
		Data contracts.WebsocketErrorResponse `json:"data"`
	}
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("expected an error frame, got %v", err)
	}
	if msg.Type != contracts.WebsocketErrorType || msg.Data.RequestType != requestType || !strings.Contains(msg.Data.Message, contains) {
		t.Fatalf("expected an error for %s containing %q, got %+v", requestType, contains, msg)
	}
}

// published returns the payloads published with the given routing key so far
func (env *wsTestEnv) published(routingKey messaging.AmqpEvent) []json.RawMessage {
	env.bus.mu.Lock()
	defer env.bus.mu.Unlock()

	var payloads []json.RawMessage
	for _, call := range env.bus.publishCalls {
		if call.RoutingKey == routingKey {
			payloads = append(payloads, call.Msg.Data)
		}
	}
	return payloads
}

// waitForPublish waits until at least n messages have been published with the routing key
func (env *wsTestEnv) waitForPublish(t *testing.T, routingKey messaging.AmqpEvent, n int) []json.RawMessage {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if payloads := env.published(routingKey); len(payloads) >= n {
			return payloads
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d %s messages, got %d", n, routingKey, len(env.published(routingKey)))
	return nil
}

func TestWebsocket_UpgradeRequiresValidTokenForRole(t *testing.T) {
	env := newWSTestEnv(t)

	cases := map[string]struct {
		path string
		dial func() (*websocket.Conn, *http.Response, error)
		want int
	}{
		"no token": {
			dial: func() (*websocket.Conn, *http.Response, error) {
				return websocket.DefaultDialer.Dial(env.url+"/ws/drivers", nil)
			},
			want: http.StatusUnauthorized,
		},
		"invalid token": {
			dial: func() (*websocket.Conn, *http.Response, error) { return env.dial(t, "/ws/drivers", "not-a-jwt") },
			want: http.StatusUnauthorized,
		},
		"rider token on driver endpoint": {
			dial: func() (*websocket.Conn, *http.Response, error) {
				return env.dial(t, "/ws/drivers", accessToken(t, testRiderID, types.RoleRider, time.Minute))
			},
			want: http.StatusForbidden,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, resp, err := tc.dial()
			if err == nil || resp == nil || resp.StatusCode != tc.want {
				t.Fatalf("expected the upgrade to be refused with %d, got %v", tc.want, resp)
			}
		})
	}
}

func TestWebsocket_ValidTokenConnectsWithBearerSubprotocol(t *testing.T) {
	env := newWSTestEnv(t)

	_, resp, err := env.dial(t, "/ws/riders", accessToken(t, testRiderID, types.RoleRider, time.Minute))
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	// Only "bearer" is echoed back, never the token
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != middleware.WebsocketAuthProtocol {
		t.Fatalf("expected subprotocol %q, got %q", middleware.WebsocketAuthProtocol, got)
	}
}

func TestWebsocket_ErrorsDoNotCloseTheConnection(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testRiderID, types.RoleRider)

	send(t, conn, "not.a.real.type", nil)
	expectError(t, conn, "not.a.real.type", "Unknown message type")

	if err := conn.WriteMessage(websocket.TextMessage, []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	expectError(t, conn, "", "Invalid message format")

	// Still usable after both failures
	send(t, conn, string(messaging.TripCmdCancelled), map[string]any{"trip": map[string]string{"id": "unknown-trip"}})
	expectError(t, conn, string(messaging.TripCmdCancelled), "Trip not found")
}

func TestWebsocket_LocationUpdatesOnATripKeepTheSocketOpen(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testDriverID, types.RoleDriver)

	update := map[string]any{"coords": map[string]float64{"latitude": 6.5, "longitude": 3.4}, "tripId": testTripID}
	send(t, conn, string(messaging.DriverCmdLocationUpdate), update)
	send(t, conn, string(messaging.DriverCmdLocationUpdate), update)

	// Both updates reach the trip's rider (looked up server-side), so the first didn't close the socket
	env.waitForPublish(t, messaging.AmqpEvent("user."+testRiderID), 2)
}

func TestWebsocket_IdleDriverLocationIsTracked(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testDriverID, types.RoleDriver)

	send(t, conn, string(messaging.DriverCmdLocationUpdate), map[string]any{"coords": map[string]float64{"latitude": 6.5, "longitude": 3.4}})

	deadline := time.Now().Add(5 * time.Second)
	for !env.redis.Exists("active_driver:" + testDriverID) {
		if time.Now().After(deadline) {
			t.Fatal("expected the driver's presence key to be set")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWebsocket_AcceptRequiresTheDriversOwnOffer(t *testing.T) {
	env := newWSTestEnv(t)
	env.trips[testTripID].Status = string(types.TripStatusSearching)
	env.trips[testTripID].DriverId = ""

	// The trip was offered to another driver
	offer, _ := json.Marshal(types.Trip{ID: testTripID, UserID: testRiderID})
	env.redis.Set(contracts.TripOfferKey(testTripID, "driver-2"), string(offer))

	conn := env.connect(t, testDriverID, types.RoleDriver)
	send(t, conn, string(messaging.DriverCmdTripAccept), map[string]any{"trip": map[string]string{"id": testTripID}})
	expectError(t, conn, string(messaging.DriverCmdTripAccept), "expired or wasn't sent to you")

	if !env.redis.Exists(contracts.TripOfferKey(testTripID, "driver-2")) {
		t.Fatal("another driver's offer must not be consumed")
	}
	if len(env.published(messaging.TripEventDriverAssigned)) != 0 {
		t.Fatal("expected no assignment without a matching offer")
	}
}

func TestWebsocket_AcceptWithOfferAssignsTheAuthenticatedDriver(t *testing.T) {
	env := newWSTestEnv(t)
	env.trips[testTripID].Status = string(types.TripStatusSearching)
	env.trips[testTripID].DriverId = ""

	offer, _ := json.Marshal(types.Trip{ID: testTripID, UserID: testRiderID})
	env.redis.Set(contracts.TripOfferKey(testTripID, testDriverID), string(offer))
	env.redis.Set(contracts.PendingTripOfferKey(testDriverID), testTripID)

	conn := env.connect(t, testDriverID, types.RoleDriver)
	send(t, conn, string(messaging.DriverCmdTripAccept), map[string]any{
		"trip":   map[string]string{"id": testTripID},
		"driver": map[string]string{"id": "spoofed-driver", "name": "Spoofed"},
	})

	payload := env.waitForPublish(t, messaging.TripEventDriverAssigned, 1)[0]
	var update messaging.TripUpdateQueuePayload
	json.Unmarshal(payload, &update)
	if update.TripID != testTripID || update.DriverID != testDriverID {
		t.Fatalf("expected the trip to be assigned to %s, got %+v", testDriverID, update)
	}

	// The rider gets the driver profile from the driver service, not the spoofed one
	notice := env.waitForPublish(t, messaging.AmqpEvent("user."+testRiderID), 1)[0]
	if !strings.Contains(string(notice), "Verified Driver") || strings.Contains(string(notice), "Spoofed") {
		t.Fatalf("expected the verified driver profile in the rider notice, got %s", notice)
	}
	if env.redis.Exists(contracts.TripOfferKey(testTripID, testDriverID)) {
		t.Fatal("expected the offer to be consumed")
	}
	if env.redis.Exists(contracts.PendingTripOfferKey(testDriverID)) {
		t.Fatal("expected the pending offer slot to be released")
	}
}

func TestWebsocket_ChatIsLimitedToTripParticipants(t *testing.T) {
	env := newWSTestEnv(t)

	outsider := env.connect(t, "rider-2", types.RoleRider)
	send(t, outsider, string(messaging.TripEventChatMessage), map[string]string{"tripId": testTripID, "message": "hello"})
	expectError(t, outsider, string(messaging.TripEventChatMessage), "Trip not found")

	rider := env.connect(t, testRiderID, types.RoleRider)
	send(t, rider, string(messaging.TripEventChatMessage), map[string]string{"tripId": testTripID, "message": "hello"})

	// Delivered to the trip's driver, with the sender taken from the token
	notice := env.waitForPublish(t, messaging.AmqpEvent("user."+testDriverID), 1)[0]
	var msg struct {
		Data types.ChatMessage `json:"data"`
	}
	json.Unmarshal(notice, &msg)
	if msg.Data.Sender != testRiderID || msg.Data.Message != "hello" {
		t.Fatalf("expected a chat message from %s, got %+v", testRiderID, msg.Data)
	}
}

func TestWebsocket_NewConnectionReplacesTheOldOne(t *testing.T) {
	env := newWSTestEnv(t)

	first := env.connect(t, testDriverID, types.RoleDriver)
	env.waitForPublish(t, messaging.DriverCmdDetailsUpdate, 1) // online

	env.connect(t, testDriverID, types.RoleDriver)
	env.waitForPublish(t, messaging.DriverCmdDetailsUpdate, 2) // online again

	first.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := first.ReadMessage(); !websocket.IsCloseError(err, ws.CloseReplaced) {
		t.Fatalf("expected the first connection to be closed with %d, got %v", ws.CloseReplaced, err)
	}

	// The replaced connection closing must not mark the still-connected driver offline
	time.Sleep(200 * time.Millisecond)
	for _, payload := range env.published(messaging.DriverCmdDetailsUpdate) {
		if strings.Contains(string(payload), string(types.DriverStatusOffline)) {
			t.Fatal("expected no offline status while the driver is still connected")
		}
	}
	if _, ok := env.hub.Get(testDriverID); !ok {
		t.Fatal("expected the new connection to stay registered")
	}
}

func TestWebsocket_ConnectionClosesWhenTokenExpires(t *testing.T) {
	env := newWSTestEnv(t)

	conn, _, err := env.dial(t, "/ws/riders", accessToken(t, testRiderID, types.RoleRider, 1500*time.Millisecond))
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, ws.CloseTokenExpired) {
		t.Fatalf("expected close code %d when the token expires, got %v", ws.CloseTokenExpired, err)
	}
}
