package events

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/retry"
	"github.com/xerdin442/wayfare/shared/types"
)

const (
	pickupLat = 6.5244
	pickupLng = 3.3792
)

type matchingFixture struct {
	handler *DriverEventsHandler
	cache   *redis.Client
	redis   *miniredis.Miniredis

	candidates []string // drivers checked for eligibility, in order
	ineligible []string
	keys       []string // exchange and routing key of each message
	messages   []messaging.AmqpMessage
	publishErr error
}

func newMatchingFixture(t *testing.T) *matchingFixture {
	t.Helper()

	mr := miniredis.RunT(t)
	f := &matchingFixture{redis: mr, cache: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
	t.Cleanup(func() { _ = f.cache.Close() })

	repo := &stubDriverRepo{getEligible: func(_ context.Context, ids []string, slug types.CarPackage) ([]string, error) {
		if slug != types.PackageSedan {
			t.Errorf("matched on package %q, want %q", slug, types.PackageSedan)
		}
		f.candidates = ids
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(f.ineligible, id) }), nil
	}}
	bus := &stubBus{publish: func(_ context.Context, exchange messaging.AmqpExchange, routingKey messaging.AmqpEvent, msg messaging.AmqpMessage) error {
		if f.publishErr != nil {
			return f.publishErr
		}
		f.keys = append(f.keys, string(exchange)+"/"+string(routingKey))
		f.messages = append(f.messages, msg)
		return nil
	}}
	f.handler = NewDriverEventsHandler(repo, bus, f.cache)
	return f
}

// addDriver places an active driver the given distance north of the pickup.
func (f *matchingFixture) addDriver(t *testing.T, id string, km float64) {
	t.Helper()

	if err := f.cache.GeoAdd(context.Background(), "drivers_locations", &redis.GeoLocation{
		Name: id, Longitude: pickupLng, Latitude: pickupLat + km/111,
	}).Err(); err != nil {
		t.Fatalf("failed to add driver location: %v", err)
	}
	f.set(t, "active_driver:"+id, "1")
}

func (f *matchingFixture) set(t *testing.T, key, value string) {
	t.Helper()
	if err := f.redis.Set(key, value); err != nil {
		t.Fatalf("failed to set %s: %v", key, err)
	}
}

func (f *matchingFixture) find(t *testing.T, event messaging.AmqpEvent, unavailableDriver string) error {
	t.Helper()

	trip := types.Trip{ID: "trip-1", UserID: "rider-1", SelectedFare: types.RideFare{
		PackageSlug: types.PackageSedan,
		Route: types.Route{Geometry: []*types.Geometry{{
			Coordinates: []*types.Coordinate{{Latitude: pickupLat, Longitude: pickupLng}},
		}}},
	}}
	return f.handler.FindAndAssignDriver(context.Background(),
		assignDelivery(t, event, messaging.AssignDriverQueuePayload{Trip: trip, DriverID: unavailableDriver}))
}

func assignDelivery(t *testing.T, event messaging.AmqpEvent, payload messaging.AssignDriverQueuePayload) messaging.AmqpDeliveryPayload {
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

func (f *matchingFixture) requireOffer(t *testing.T, driverID string) {
	t.Helper()

	want := string(messaging.GatewayExchange) + "/user." + driverID
	if !slices.Equal(f.keys, []string{want}) {
		t.Fatalf("published %v, want a trip request to %s", f.keys, driverID)
	}

	var request struct {
		Type string     `json:"type"`
		Data types.Trip `json:"data"`
	}
	if err := json.Unmarshal(f.messages[0].Data, &request); err != nil {
		t.Fatalf("failed to decode trip request: %v", err)
	}
	if request.Type != string(messaging.DriverEventTripRequest) || request.Data.ID != "trip-1" {
		t.Fatalf("unexpected trip request: %+v", request)
	}

	// The gateway only accepts a response that matches a stored offer
	for _, key := range []string{contracts.TripOfferKey("trip-1", driverID), contracts.PendingTripOfferKey(driverID)} {
		if ttl := f.redis.TTL(key); ttl != contracts.TripOfferTTL {
			t.Fatalf("%s expires in %v, want %v", key, ttl, contracts.TripOfferTTL)
		}
	}
}

func TestFindAndAssignDriverOffersTripToNearestDriver(t *testing.T) {
	f := newMatchingFixture(t)
	f.addDriver(t, "far", 3)
	f.addDriver(t, "near", 1)
	f.addDriver(t, "out-of-range", 8)

	if err := f.find(t, messaging.TripEventCreated, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"near", "far"}; !slices.Equal(f.candidates, want) {
		t.Fatalf("candidates = %v, want %v", f.candidates, want)
	}
	f.requireOffer(t, "near")
}

func TestFindAndAssignDriverSkipsIneligibleDriver(t *testing.T) {
	f := newMatchingFixture(t)
	f.addDriver(t, "ineligible", 1)
	f.addDriver(t, "eligible", 2)
	f.ineligible = []string{"ineligible"}

	if err := f.find(t, messaging.TripEventCreated, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	f.requireOffer(t, "eligible")
}

func TestFindAndAssignDriverSkipsDriverDecidingOnAnotherTrip(t *testing.T) {
	f := newMatchingFixture(t)
	f.addDriver(t, "deciding", 1)
	f.addDriver(t, "free", 2)
	f.set(t, contracts.PendingTripOfferKey("deciding"), "trip-2")

	if err := f.find(t, messaging.TripEventCreated, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"free"}; !slices.Equal(f.candidates, want) {
		t.Fatalf("candidates = %v, want %v", f.candidates, want)
	}
	f.requireOffer(t, "free")
	if got, _ := f.redis.Get(contracts.PendingTripOfferKey("deciding")); got != "trip-2" {
		t.Fatalf("the other trip's offer was changed to %q", got)
	}
}

func TestFindAndAssignDriverRemovesInactiveDrivers(t *testing.T) {
	f := newMatchingFixture(t)
	f.addDriver(t, "inactive", 1)
	f.addDriver(t, "active", 2)
	f.redis.Del("active_driver:inactive")

	if err := f.find(t, messaging.TripEventCreated, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	f.requireOffer(t, "active")

	tracked, err := f.redis.ZMembers("drivers_locations")
	if err != nil {
		t.Fatalf("failed to read tracked drivers: %v", err)
	}
	if !slices.Equal(tracked, []string{"active"}) {
		t.Fatalf("tracked drivers = %v, want only the active one", tracked)
	}
}

func TestFindAndAssignDriverMovesOnFromUnavailableDriver(t *testing.T) {
	for _, event := range []messaging.AmqpEvent{messaging.TripEventDriverNotInterested, messaging.TripEventDriverNotAvailable} {
		t.Run(string(event), func(t *testing.T) {
			f := newMatchingFixture(t)
			f.addDriver(t, "declined", 1)
			f.addDriver(t, "next", 2)
			f.set(t, contracts.TripOfferKey("trip-1", "declined"), "{}")
			f.set(t, contracts.PendingTripOfferKey("declined"), "trip-1")

			if err := f.find(t, event, "declined"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			f.requireOffer(t, "next")

			// The driver can take other trips, but isn't offered this one again
			if f.redis.Exists(contracts.TripOfferKey("trip-1", "declined")) || f.redis.Exists(contracts.PendingTripOfferKey("declined")) {
				t.Fatal("the declined offer was not released")
			}
			if declined, err := f.redis.IsMember("blacklisted_drivers:trip-1", "declined"); err != nil || !declined {
				t.Fatalf("the driver was not blacklisted for the trip (err: %v)", err)
			}
			if ttl := f.redis.TTL("blacklisted_drivers:trip-1"); ttl != 15*time.Minute {
				t.Fatalf("blacklist expires in %v, want 15m", ttl)
			}
		})
	}
}

func TestFindAndAssignDriverReportsNoDrivers(t *testing.T) {
	f := newMatchingFixture(t)

	if err := f.find(t, messaging.TripEventCreated, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{
		string(messaging.ServicesExchange) + "/" + string(messaging.TripEventNoDriversFound),
		string(messaging.GatewayExchange) + "/user.rider-1",
	}
	if !slices.Equal(f.keys, want) {
		t.Fatalf("published %v, want %v", f.keys, want)
	}

	var update messaging.TripUpdateQueuePayload
	if err := json.Unmarshal(f.messages[0].Data, &update); err != nil || update.TripID != "trip-1" {
		t.Fatalf("unexpected trip update %+v (err: %v)", update, err)
	}
	var notice contracts.WebsocketMessage
	if err := json.Unmarshal(f.messages[1].Data, &notice); err != nil || notice.Type != string(messaging.TripEventNoDriversFound) {
		t.Fatalf("unexpected rider message %+v (err: %v)", notice, err)
	}
}

func TestFindAndAssignDriverReleasesOfferWhenRequestCannotBeSent(t *testing.T) {
	f := newMatchingFixture(t)
	f.addDriver(t, "driver-1", 1)
	f.publishErr = errors.New("broker unavailable")

	if err := f.find(t, messaging.TripEventCreated, ""); err == nil || retry.IsPermanent(err) {
		t.Fatalf("expected a retryable error, got %v", err)
	}
	if f.redis.Exists(contracts.PendingTripOfferKey("driver-1")) || f.redis.Exists(contracts.TripOfferKey("trip-1", "driver-1")) {
		t.Fatal("the unsent offer still blocks the driver")
	}

	// The retry can offer the trip to the same driver
	f.publishErr = nil
	if err := f.find(t, messaging.TripEventCreated, ""); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	f.requireOffer(t, "driver-1")
}

func TestFindAndAssignDriverRejectsTripWithoutPickup(t *testing.T) {
	routes := map[string][]*types.Geometry{
		"no geometry":    nil,
		"no coordinates": {{}},
		"null pickup":    {{Coordinates: []*types.Coordinate{nil}}},
	}

	for name, geometry := range routes {
		t.Run(name, func(t *testing.T) {
			f := newMatchingFixture(t)
			err := f.handler.FindAndAssignDriver(context.Background(), assignDelivery(t, messaging.TripEventCreated,
				messaging.AssignDriverQueuePayload{Trip: types.Trip{
					ID: "trip-1", SelectedFare: types.RideFare{Route: types.Route{Geometry: geometry}},
				}}))
			if !retry.IsPermanent(err) {
				t.Fatalf("expected a permanent failure, got %v", err)
			}
		})
	}
}
