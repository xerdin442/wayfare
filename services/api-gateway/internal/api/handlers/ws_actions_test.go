package handlers

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const genericError = "Something went wrong"

var allTripStatuses = []types.TripStatus{
	types.TripStatusSearching, types.TripStatusAborted, types.TripStatusMatched, types.TripStatusActive,
	types.TripStatusAwaitingPayment, types.TripStatusCompleted, types.TripStatusCancelled,
}

// act sends a message and returns the error it was answered with, if any, and what it
// published. Messages on a connection are handled in order, so once the unknown message
// sent after it is answered, the action has finished.
func (env *wsTestEnv) act(t *testing.T, conn *websocket.Conn, msgType messaging.AmqpEvent, data any) (string, []publishCall) {
	t.Helper()
	const marker = "test.done"

	readUntilDone := func() (message string) {
		send(t, conn, marker, nil)
		for {
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var msg struct {
				Data contracts.WebsocketErrorResponse `json:"data"`
			}
			if err := conn.ReadJSON(&msg); err != nil {
				t.Fatalf("connection failed: %v", err)
			}
			if msg.Data.RequestType == marker {
				return message
			}
			message = msg.Data.Message
		}
	}

	readUntilDone() // the driver's online status is published before the first message is read
	before := len(env.allPublished())
	send(t, conn, string(msgType), data)
	message := readUntilDone()
	return message, env.allPublished()[before:]
}

// allPublished leaves out analytics, which mirror the driver status updates
func (env *wsTestEnv) allPublished() []publishCall {
	env.bus.mu.Lock()
	defer env.bus.mu.Unlock()

	var calls []publishCall
	for _, call := range env.bus.publishCalls {
		if call.Exchange != messaging.AnalyticsExchange {
			calls = append(calls, call)
		}
	}
	return calls
}

type wantPublish struct {
	key      messaging.AmqpEvent
	contains []string
}

func requirePublished(t *testing.T, calls []publishCall, want ...wantPublish) {
	t.Helper()

	if len(calls) != len(want) {
		t.Fatalf("expected %d messages, got %+v", len(want), calls)
	}
	for i, w := range want {
		exchange := messaging.ServicesExchange
		if strings.HasPrefix(string(w.key), "user.") {
			exchange = messaging.GatewayExchange
		}
		if calls[i].RoutingKey != w.key || calls[i].Exchange != exchange {
			t.Fatalf("message %d: expected %s on %s, got %s on %s", i, w.key, exchange, calls[i].RoutingKey, calls[i].Exchange)
		}
		for _, text := range w.contains {
			if !strings.Contains(string(calls[i].Msg.Data), text) {
				t.Fatalf("message %d (%s): expected %s in %s", i, w.key, text, calls[i].Msg.Data)
			}
		}
	}
}

func toRider(event messaging.AmqpEvent) wantPublish {
	return wantPublish{"user." + testRiderID, []string{`"type":"` + string(event) + `"`}}
}

func toDriver(event messaging.AmqpEvent) wantPublish {
	return wantPublish{"user." + testDriverID, []string{`"type":"` + string(event) + `"`}}
}

func driverStatus(s types.DriverStatus) wantPublish {
	return wantPublish{messaging.DriverCmdDetailsUpdate, []string{`"` + testDriverID + `"`, `"` + string(s) + `"`}}
}

func TestWebsocket_TripActionsOnlyRunInTheRightStatus(t *testing.T) {
	trip := map[string]any{"trip": map[string]string{"id": testTripID}}
	tripID := `"trip_id":"` + testTripID + `"`

	cases := map[string]struct {
		userID  string
		role    types.UserRole
		action  messaging.AmqpEvent
		data    any
		allowed []types.TripStatus
		want    []wantPublish
	}{
		"driver arrives": {
			testDriverID, types.RoleDriver, messaging.DriverCmdTripPickup, trip,
			[]types.TripStatus{types.TripStatusMatched},
			[]wantPublish{toRider(messaging.TripEventDriverArrival)},
		},
		"driver starts the trip": {
			testDriverID, types.RoleDriver, messaging.DriverCmdStartTrip, trip,
			[]types.TripStatus{types.TripStatusMatched},
			[]wantPublish{{messaging.TripCmdStarted, []string{tripID, `"started_at":"2`}}, toRider(messaging.TripCmdStarted)},
		},
		"driver ends the trip": {
			testDriverID, types.RoleDriver, messaging.DriverCmdEndTrip, trip,
			[]types.TripStatus{types.TripStatusActive},
			[]wantPublish{{messaging.DriverCmdEndTrip, []string{tripID, `"ended_at":"2`}}, toRider(messaging.TripEventPaymentRequired)},
		},
		"driver cancels": {
			testDriverID, types.RoleDriver, messaging.TripCmdCancelled, trip,
			[]types.TripStatus{types.TripStatusMatched},
			[]wantPublish{{messaging.TripCmdCancelled, []string{tripID}}, toRider(messaging.TripCmdCancelled), driverStatus(types.DriverStatusOnline)},
		},
		"driver receives cash": {
			testDriverID, types.RoleDriver, messaging.PaymentEventCashReceived, trip,
			[]types.TripStatus{types.TripStatusAwaitingPayment},
			// The amount comes from the trip, never from the driver
			[]wantPublish{{messaging.PaymentEventCashReceived, []string{tripID, `"rider_id":"` + testRiderID + `"`, `"amount":500000`}}},
		},
		"driver shares their location": {
			testDriverID, types.RoleDriver, messaging.DriverCmdLocationUpdate,
			map[string]any{"coords": map[string]float64{"latitude": 6.5, "longitude": 3.4}, "tripId": testTripID},
			[]types.TripStatus{types.TripStatusMatched, types.TripStatusActive},
			[]wantPublish{toRider(messaging.DriverCmdLocationUpdate)},
		},
		"rider cancels": {
			testRiderID, types.RoleRider, messaging.TripCmdCancelled, trip,
			[]types.TripStatus{types.TripStatusSearching, types.TripStatusMatched},
			[]wantPublish{{messaging.TripCmdCancelled, []string{tripID}}, toDriver(messaging.TripCmdCancelled), driverStatus(types.DriverStatusOnline)},
		},
		"rider prefers cash": {
			testRiderID, types.RoleRider, messaging.PaymentEventCashOptionPreferred, trip,
			[]types.TripStatus{types.TripStatusAwaitingPayment},
			[]wantPublish{toDriver(messaging.PaymentEventCashOptionPreferred)},
		},
		"rider rates the trip": {
			testRiderID, types.RoleRider, messaging.TripCmdRated,
			map[string]any{"tripId": testTripID, "rating": 4, "comment": "Smooth ride"},
			[]types.TripStatus{types.TripStatusCompleted},
			[]wantPublish{{messaging.TripCmdRated, []string{tripID, `"rating":4`, `"rider_comment":"Smooth ride"`}}},
		},
		"rider sends a chat message": {
			testRiderID, types.RoleRider, messaging.TripEventChatMessage,
			map[string]string{"tripId": testTripID, "message": "hello"},
			[]types.TripStatus{types.TripStatusMatched, types.TripStatusActive, types.TripStatusAwaitingPayment},
			[]wantPublish{toDriver(messaging.TripEventChatMessage)},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, tripStatus := range allTripStatuses {
				env := newWSTestEnv(t)
				env.trips[testTripID].Status = string(tripStatus)

				message, calls := env.act(t, env.connect(t, tc.userID, tc.role), tc.action, tc.data)
				if slices.Contains(tc.allowed, tripStatus) {
					if message != "" {
						t.Fatalf("%s: unexpected error %q", tripStatus, message)
					}
					requirePublished(t, calls, tc.want...)
					continue
				}
				if !strings.Contains(message, "unavailable while the trip is "+string(tripStatus)) {
					t.Fatalf("%s: expected the action to be refused, got %q", tripStatus, message)
				}
				requirePublished(t, calls)
			}

			// Another user with the same role is never told that the trip exists
			env := newWSTestEnv(t)
			env.trips[testTripID].Status = string(tc.allowed[0])
			message, calls := env.act(t, env.connect(t, "outsider", tc.role), tc.action, tc.data)
			if message != "Trip not found" {
				t.Fatalf("expected an outsider to be refused, got %q", message)
			}
			requirePublished(t, calls)
		})
	}
}

func TestWebsocket_CancellingBeforeAMatchNotifiesNoDriver(t *testing.T) {
	env := newWSTestEnv(t)
	env.trips[testTripID].Status = string(types.TripStatusSearching)
	env.trips[testTripID].DriverId = ""

	message, calls := env.act(t, env.connect(t, testRiderID, types.RoleRider), messaging.TripCmdCancelled,
		map[string]any{"trip": map[string]string{"id": testTripID}})
	if message != "" {
		t.Fatalf("unexpected error %q", message)
	}
	requirePublished(t, calls, wantPublish{messaging.TripCmdCancelled, []string{testTripID}})
}

func TestWebsocket_RolesCannotUseEachOthersActions(t *testing.T) {
	env := newWSTestEnv(t)
	rider := env.connect(t, testRiderID, types.RoleRider)
	driver := env.connect(t, testDriverID, types.RoleDriver)

	for action, conn := range map[messaging.AmqpEvent]*websocket.Conn{
		messaging.DriverCmdStartTrip:              rider,
		messaging.DriverCmdEndTrip:                rider,
		messaging.DriverCmdTripAccept:             rider,
		messaging.PaymentEventCashReceived:        rider,
		messaging.TripCmdRated:                    driver,
		messaging.PaymentEventCashOptionPreferred: driver,
	} {
		message, calls := env.act(t, conn, action, map[string]any{"trip": map[string]string{"id": testTripID}, "tripId": testTripID, "rating": 5})
		if !strings.Contains(message, "Unknown message type") || len(calls) != 0 {
			t.Fatalf("%s: expected the action to be unknown to the other role, got %q and %+v", action, message, calls)
		}
	}
}

func TestWebsocket_InvalidRequestsAreRefused(t *testing.T) {
	env := newWSTestEnv(t)
	env.trips[testTripID].Status = string(types.TripStatusCompleted)
	conn := env.connect(t, testRiderID, types.RoleRider)

	cases := map[string]struct {
		action messaging.AmqpEvent
		data   any
		want   string
	}{
		"wrong data type":  {messaging.TripCmdRated, "not an object", "Invalid message data"},
		"rating too low":   {messaging.TripCmdRated, map[string]any{"tripId": testTripID, "rating": 0}, "between 1 and 5"},
		"rating too high":  {messaging.TripCmdRated, map[string]any{"tripId": testTripID, "rating": 6}, "between 1 and 5"},
		"no trip ID":       {messaging.TripCmdCancelled, map[string]any{}, "Trip not found"},
		"blank message":    {messaging.TripEventChatMessage, map[string]any{"tripId": testTripID, "message": "  \n "}, "can't be empty"},
		"message too long": {messaging.TripEventChatMessage, map[string]any{"tripId": testTripID, "message": strings.Repeat("a", maxChatMessageLength+1)}, "can't be longer"},
	}
	for name, tc := range cases {
		message, calls := env.act(t, conn, tc.action, tc.data)
		if !strings.Contains(message, tc.want) || len(calls) != 0 {
			t.Fatalf("%s: expected %q and nothing published, got %q and %+v", name, tc.want, message, calls)
		}
	}
}

func TestWebsocket_LongestChatMessageFitsAndIsKept(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testDriverID, types.RoleDriver)

	// Emoji take four bytes each, so this is the largest message the limit allows
	longest := strings.Repeat("🚕", maxChatMessageLength)
	message, calls := env.act(t, conn, messaging.TripEventChatMessage, map[string]string{"tripId": testTripID, "message": longest})
	if message != "" {
		t.Fatalf("unexpected error %q", message)
	}
	requirePublished(t, calls, toRider(messaging.TripEventChatMessage))

	key := "trip_chat_history:" + testTripID
	history, err := env.redis.List(key)
	if err != nil || len(history) != 1 {
		t.Fatalf("expected one saved message, got %d (%v)", len(history), err)
	}
	var saved types.ChatMessage
	if err := json.Unmarshal([]byte(history[0]), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Message != longest || saved.Sender != testDriverID || saved.Role != types.RoleDriver {
		t.Fatalf("expected the driver's message to be saved, got one from %s (%s)", saved.Sender, saved.Role)
	}
	if env.redis.TTL(key) != 2*time.Hour {
		t.Fatalf("expected the chat to be kept for 2 hours, got %v", env.redis.TTL(key))
	}
}

// offerTrip records an offer the way the driver service does
func (env *wsTestEnv) offerTrip(t *testing.T) {
	t.Helper()
	env.trips[testTripID].Status = string(types.TripStatusSearching)
	env.trips[testTripID].DriverId = ""

	offer, err := json.Marshal(types.Trip{ID: testTripID, UserID: testRiderID})
	if err != nil {
		t.Fatal(err)
	}
	env.redis.Set(contracts.TripOfferKey(testTripID, testDriverID), string(offer))
	env.redis.Set(contracts.PendingTripOfferKey(testDriverID), testTripID)
}

func TestWebsocket_DeclinePassesTheTripOnOnce(t *testing.T) {
	env := newWSTestEnv(t)
	env.offerTrip(t)
	conn := env.connect(t, testDriverID, types.RoleDriver)
	trip := map[string]any{"trip": map[string]string{"id": testTripID, "userID": "spoofed-rider"}}

	message, calls := env.act(t, conn, messaging.DriverCmdTripDecline, trip)
	if message != "" {
		t.Fatalf("unexpected error %q", message)
	}
	requirePublished(t, calls, wantPublish{messaging.TripEventDriverNotInterested, []string{testRiderID, `"driver_id":"` + testDriverID + `"`}})
	if strings.Contains(string(calls[0].Msg.Data), "spoofed") {
		t.Fatal("expected the trip to come from the stored offer, not the message")
	}
	if env.redis.Exists(contracts.PendingTripOfferKey(testDriverID)) {
		t.Fatal("expected the driver to be free for other offers")
	}

	for _, action := range []messaging.AmqpEvent{messaging.DriverCmdTripDecline, messaging.DriverCmdTripAccept} {
		if message, calls := env.act(t, conn, action, trip); !strings.Contains(message, "expired") || len(calls) != 0 {
			t.Fatalf("expected the used offer to be refused, got %q and %+v", message, calls)
		}
	}
}

func TestWebsocket_AcceptingACancelledTripAssignsNobody(t *testing.T) {
	env := newWSTestEnv(t)
	env.offerTrip(t)
	env.trips[testTripID].Status = string(types.TripStatusCancelled)

	message, calls := env.act(t, env.connect(t, testDriverID, types.RoleDriver), messaging.DriverCmdTripAccept,
		map[string]any{"trip": map[string]string{"id": testTripID}})
	if message != "This trip is no longer available" {
		t.Fatalf("expected the driver to be told the trip is gone, got %q", message)
	}
	requirePublished(t, calls)
}

// The offer is used up by accepting it, so if the driver can't be assigned the trip has
// to go to someone else. Otherwise the rider waits until the search is given up.
func TestWebsocket_FailedAcceptPassesTheTripToTheNextDriver(t *testing.T) {
	cases := map[string]struct {
		breakEnv func(*wsTestEnv)
		want     string
	}{
		"driver not allowed to take trips": {
			func(env *wsTestEnv) {
				env.driverClient.err = status.Error(codes.PermissionDenied, "Please, clear your outstanding returns")
			},
			"clear your outstanding returns",
		},
		"driver service down": {
			func(env *wsTestEnv) { env.driverClient.err = status.Error(codes.Unavailable, "connection refused") },
			genericError,
		},
		"trip service down": {
			func(env *wsTestEnv) { env.tripClient.err = status.Error(codes.Unavailable, "connection refused") },
			genericError,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newWSTestEnv(t)
			env.offerTrip(t)
			tc.breakEnv(env)

			message, calls := env.act(t, env.connect(t, testDriverID, types.RoleDriver), messaging.DriverCmdTripAccept,
				map[string]any{"trip": map[string]string{"id": testTripID}})
			if !strings.Contains(message, tc.want) {
				t.Fatalf("expected an error containing %q, got %q", tc.want, message)
			}
			requirePublished(t, calls, wantPublish{messaging.TripEventDriverNotInterested, []string{testTripID, `"driver_id":"` + testDriverID + `"`}})
		})
	}
}

func TestWebsocket_RegionBoundsAreSentToTheRider(t *testing.T) {
	env := newWSTestEnv(t)
	conn := env.connect(t, testRiderID, types.RoleRider)

	send(t, conn, string(messaging.TripCmdRegionBoundsRequest), map[string]any{"pickup": map[string]float64{"latitude": 6.5, "longitude": 3.4}})
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, reply, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{`"type":"` + string(messaging.TripCmdRegionBoundsRequest) + `"`, `"region_id":"lagos"`, `"min_latitude":6.5`, `"min_longitude":3.4`} {
		if !strings.Contains(string(reply), text) {
			t.Fatalf("expected %s in %s", text, reply)
		}
	}
}

func TestWebsocket_InternalErrorsAreNotSentToTheClient(t *testing.T) {
	env := newWSTestEnv(t)
	env.tripClient.err = status.Error(codes.Internal, "mongo at 10.0.0.5 refused the connection")
	conn := env.connect(t, testRiderID, types.RoleRider)

	for action, data := range map[messaging.AmqpEvent]any{
		messaging.TripCmdCancelled:           map[string]any{"trip": map[string]string{"id": testTripID}},
		messaging.TripCmdRegionBoundsRequest: map[string]any{"pickup": map[string]float64{"latitude": 6.5, "longitude": 3.4}},
	} {
		message, calls := env.act(t, conn, action, data)
		if !strings.Contains(message, genericError) || strings.Contains(message, "mongo") || len(calls) != 0 {
			t.Fatalf("%s: expected only a generic error, got %q and %+v", action, message, calls)
		}
	}
}
