package events

import (
	"reflect"
	"testing"

	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/types"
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
