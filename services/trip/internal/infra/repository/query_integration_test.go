//go:build integration

package repo

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/mongotest"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var pickup = orb.Point{3.3792, 6.5244}

func routeFrom(point orb.Point) models.RouteDetails {
	return models.RouteDetails{
		Pickup:      models.GeoPoint{Type: "Point", Coordinates: point},
		Destination: models.GeoPoint{Type: "Point", Coordinates: orb.Point{3.3947, 6.4541}},
		Addresses:   []string{"Yaba", "Lagos Island"},
		Distance:    10,
		Duration:    20,
	}
}

func newTrip(status types.TripStatus) models.TripModel {
	return models.TripModel{
		ID: bson.NewObjectID(), UserID: bson.NewObjectID(), DriverID: bson.NewObjectID(), Region: "Lagos", Status: status,
		RideFare: 500_000, CarPackage: types.PackageSedan, Route: routeFrom(pickup), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
}

func addRegion(t *testing.T, r *TripRepository) bson.ObjectID {
	t.Helper()
	id := bson.NewObjectID()
	mongotest.Insert(t, r.regionColl, models.RegionModel{ID: id, Name: "Lagos", Boundary: models.GeoPolygon{
		Type: "Polygon", Coordinates: orb.Polygon{{{3.0, 6.3}, {3.7, 6.3}, {3.7, 6.8}, {3.0, 6.8}, {3.0, 6.3}}},
	}})
	return id
}

// previewFare stores one fare the way a trip preview does and returns its ID.
func previewFare(t *testing.T, r *TripRepository, userID, regionID bson.ObjectID) string {
	t.Helper()
	fares := []*pb.RideFare{{PackageSlug: string(types.PackageSedan), Amount: 500_000}}
	if err := r.StoreRideFares(context.Background(), fares, routeFrom(pickup), userID.Hex(), regionID.Hex()); err != nil {
		t.Fatalf("failed to store ride fares: %v", err)
	}
	return fares[0].Id
}

func TestGetRegionBoundsAndPricing(t *testing.T) {
	ctx, r := context.Background(), NewTripRepository(mongotest.Database(t))
	regionID := addRegion(t, r)
	mongotest.Insert(t, r.pricingColl,
		models.PricingModel{RegionID: regionID, CarPackage: types.PackageSedan, BaseFee: 50_000},
		models.PricingModel{RegionID: bson.NewObjectID(), CarPackage: types.PackageSUV},
	)

	region, err := r.GetRegionBounds(ctx, pickup)
	if err != nil || region.ID != regionID {
		t.Fatalf("got region %+v (err: %v)", region, err)
	}
	if _, err := r.GetRegionBounds(ctx, orb.Point{7.4, 9.0}); !errors.Is(err, util.ErrUnsupportedLocation) {
		t.Fatalf("expected ErrUnsupportedLocation, got %v", err)
	}

	pricing, err := r.GetPricingPerRegion(ctx, regionID.Hex())
	if err != nil || len(pricing) != 1 || pricing[0].BaseFee != 50_000 {
		t.Fatalf("got pricing %+v (err: %v)", pricing, err)
	}
}

func TestCreateTripUsesFareOnce(t *testing.T) {
	ctx, r := context.Background(), NewTripRepository(mongotest.Database(t))
	regionID, userID := addRegion(t, r), bson.NewObjectID()
	fareID := previewFare(t, r, userID, regionID)

	if _, err := r.CreateTrip(ctx, fareID, bson.NewObjectID().Hex()); !errors.Is(err, util.ErrTripSessionExpired) {
		t.Fatalf("another rider used the fare: %v", err)
	}

	created, err := r.CreateTrip(ctx, fareID, userID.Hex())
	if err != nil {
		t.Fatalf("failed to create trip: %v", err)
	}
	trip, err := r.GetTripByID(ctx, created.ID.Hex())
	if err != nil {
		t.Fatalf("failed to get trip: %v", err)
	}
	if trip.UserID != userID || trip.Status != types.TripStatusSearching || trip.RideFare != 500_000 || trip.Region != "Lagos" || trip.Route.Pickup.Coordinates != pickup {
		t.Fatalf("stored trip differs: %+v", trip)
	}

	if _, err := r.CreateTrip(ctx, previewFare(t, r, userID, regionID), userID.Hex()); !errors.Is(err, util.ErrTripInProgress) {
		t.Fatalf("expected ErrTripInProgress, got %v", err)
	}
	if _, applied, err := r.UpdateTrip(ctx, created.ID.Hex(), &TripUpdateData{NewStatus: types.TripStatusCancelled}); !applied || err != nil {
		t.Fatalf("failed to cancel trip: %v", err)
	}
	if _, err := r.CreateTrip(ctx, fareID, userID.Hex()); !errors.Is(err, util.ErrTripSessionExpired) {
		t.Fatalf("the fare was used twice: %v", err)
	}
}

func TestCreateTripRejectsExpiredFare(t *testing.T) {
	r := NewTripRepository(mongotest.Database(t))
	fare := models.RideFareModel{
		ID: bson.NewObjectID(), UserID: bson.NewObjectID(), RegionID: addRegion(t, r),
		CarPackage: types.PackageSedan, ExpiresAt: time.Now().Add(-time.Second), Route: routeFrom(pickup),
	}
	mongotest.Insert(t, r.rideFareColl, fare)

	if _, err := r.CreateTrip(context.Background(), fare.ID.Hex(), fare.UserID.Hex()); !errors.Is(err, util.ErrTripSessionExpired) {
		t.Fatalf("expected ErrTripSessionExpired, got %v", err)
	}
}

func TestConcurrentRequestsStartOneTrip(t *testing.T) {
	r := NewTripRepository(mongotest.Database(t))
	regionID, userID := addRegion(t, r), bson.NewObjectID()

	fares := make([]string, 8)
	for i := range fares {
		fares[i] = previewFare(t, r, userID, regionID)
	}

	created := 0
	for _, err := range mongotest.Concurrently(len(fares), func(i int) error {
		_, err := r.CreateTrip(context.Background(), fares[i], userID.Hex())
		return err
	}) {
		switch {
		case err == nil:
			created++
		case !errors.Is(err, util.ErrTripInProgress):
			t.Errorf("expected ErrTripInProgress, got %v", err)
		}
	}
	if created != 1 {
		t.Fatalf("%d trips were started", created)
	}
}

func TestUpdateTripCompletesOnceWithRatingAndCredit(t *testing.T) {
	ctx, r := context.Background(), NewTripRepository(mongotest.Database(t))
	trip := newTrip(types.TripStatusAwaitingPayment)
	mongotest.Insert(t, r.tripColl, trip)
	id := trip.ID.Hex()

	completion := &TripUpdateData{
		NewStatus: types.TripStatusCompleted, AllowedFrom: []types.TripStatus{types.TripStatusAwaitingPayment},
		Rating: 5, RiderComment: "Smooth ride", DriverTip: 20_000,
		DriverCredit: &models.DriverCredit{Tip: 20_000, TransactionFee: 7_500},
	}
	results := make([]bool, 8)
	for _, err := range mongotest.Concurrently(len(results), func(i int) (err error) {
		_, results[i], err = r.UpdateTrip(ctx, id, completion)
		return err
	}) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	applied := 0
	for _, result := range results {
		if result {
			applied++
		}
	}
	if applied != 1 {
		t.Fatalf("the trip was completed %d times", applied)
	}

	// The credit stays until it is cleared, and a repeat can't bring it back
	stored, err := r.GetTripByID(ctx, id)
	if err != nil {
		t.Fatalf("failed to get trip: %v", err)
	}
	if stored.Rating != 5 || stored.DriverTip != 20_000 || stored.DriverCredit == nil || *stored.DriverCredit != *completion.DriverCredit {
		t.Fatalf("stored trip differs: %+v", stored)
	}
	if err := r.ClearDriverCredit(ctx, id); err != nil {
		t.Fatalf("failed to clear credit: %v", err)
	}
	if repeated, applied, err := r.UpdateTrip(ctx, id, completion); applied || err != nil || repeated.DriverCredit != nil {
		t.Fatalf("a repeated completion changed the trip: applied %v, %+v (err: %v)", applied, repeated, err)
	}
}

func TestUpdateTripRejectsInvalidChanges(t *testing.T) {
	ctx, r := context.Background(), NewTripRepository(mongotest.Database(t))
	trip := newTrip(types.TripStatusCompleted)
	mongotest.Insert(t, r.tripColl, trip)

	if _, _, err := r.UpdateTrip(ctx, trip.ID.Hex(), &TripUpdateData{
		NewStatus: types.TripStatusActive, AllowedFrom: []types.TripStatus{types.TripStatusMatched},
	}); !errors.Is(err, util.ErrInvalidTripTransition) {
		t.Fatalf("expected ErrInvalidTripTransition, got %v", err)
	}

	var serverErr mongo.ServerError
	if _, _, err := r.UpdateTrip(ctx, trip.ID.Hex(), &TripUpdateData{Rating: 6}); !errors.As(err, &serverErr) || !serverErr.HasErrorCode(121) {
		t.Fatalf("expected the validator to reject a rating of 6, got %v", err)
	}
	if _, _, err := r.UpdateTrip(ctx, bson.NewObjectID().Hex(), &TripUpdateData{Rating: 5}); !errors.Is(err, util.ErrDocumentNotFound) {
		t.Fatalf("expected ErrDocumentNotFound, got %v", err)
	}
}

func TestUpdateDriverRatingAndTier(t *testing.T) {
	ctx, db := context.Background(), mongotest.Database(t)
	r := NewTripRepository(db)
	drivers, err := models.CreateDriversCollection(db, "drivers")
	if err != nil {
		t.Fatalf("failed to create drivers collection: %v", err)
	}

	lastYear := time.Now().AddDate(-1, 0, -1)
	tests := []struct {
		name          string
		recent, old   int   // completed trips
		ratings       []int // ratings of the first recent trips
		oldRating     int32
		wantRating    float64
		wantLifetime  float64
		wantTier      types.DriverTier
		initialRating float64
	}{
		{name: "rated", recent: 3, ratings: []int{5, 5}, wantRating: 31.0 / 9, wantLifetime: 5, wantTier: types.TierBronze},
		{name: "not rated yet", recent: 1, wantRating: 3, wantTier: types.TierBronze},
		{name: "old trips count for the lifetime rating only", recent: 1, ratings: []int{5}, old: 300, oldRating: 1, wantRating: 26.0 / 8, wantLifetime: 305.0 / 301, wantTier: types.TierBronze},
		{name: "silver", recent: 300, wantRating: 3, wantTier: types.TierSilver},
		{name: "gold", recent: 1000, wantRating: 3, wantTier: types.TierGold},
		{name: "no trips", initialRating: 4.2, wantRating: 4.2, wantTier: types.TierBronze},
	}

	ids := make([]bson.ObjectID, len(tests))
	for i, tt := range tests {
		ids[i] = bson.NewObjectID()
		mongotest.Insert(t, drivers, models.DriverModel{
			ID: ids[i], Email: ids[i].Hex(), VerificationPhotos: []string{}, CarPackage: types.PackageSedan,
			Tier: types.TierBronze, Status: types.DriverStatusOffline, CurrentRating: tt.initialRating, AvailableBalance: 100,
		})

		var trips []any
		for n := range tt.recent + tt.old {
			trip := newTrip(types.TripStatusCompleted)
			trip.DriverID = ids[i]
			if n < len(tt.ratings) {
				trip.Rating = int32(tt.ratings[n])
			}
			if n >= tt.recent {
				trip.CreatedAt, trip.Rating = lastYear, tt.oldRating
			}
			trips = append(trips, trip)
		}
		// Cancelled trips never count
		cancelled := newTrip(types.TripStatusCancelled)
		cancelled.DriverID, cancelled.Rating = ids[i], 1
		mongotest.Insert(t, r.tripColl, append(trips, cancelled)...)
	}

	if err := r.UpdateDriverRatingAndTier(ctx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var driver models.DriverModel
			if err := drivers.FindOne(ctx, bson.M{"_id": ids[i]}).Decode(&driver); err != nil {
				t.Fatalf("failed to get driver: %v", err)
			}
			if math.Abs(driver.CurrentRating-tt.wantRating) > 1e-9 || math.Abs(driver.LifetimeRatingAvg-tt.wantLifetime) > 1e-9 || driver.Tier != tt.wantTier {
				t.Fatalf("rating %v, lifetime %v, tier %s; want %v, %v, %s",
					driver.CurrentRating, driver.LifetimeRatingAvg, driver.Tier, tt.wantRating, tt.wantLifetime, tt.wantTier)
			}
			if driver.AvailableBalance != 100 {
				t.Fatalf("the balance changed to %d", driver.AvailableBalance)
			}
		})
	}
}

func TestGetActiveTripRequestsCountsNearbyOngoingTrips(t *testing.T) {
	r := NewTripRepository(mongotest.Database(t))

	for _, tt := range []struct {
		status types.TripStatus
		km     float64
	}{
		{types.TripStatusMatched, 0},
		{types.TripStatusActive, 4.5},
		{types.TripStatusAwaitingPayment, 1},
		{types.TripStatusActive, 6},
		{types.TripStatusSearching, 1},
		{types.TripStatusCompleted, 1},
	} {
		trip := newTrip(tt.status)
		trip.Route = routeFrom(orb.Point{pickup.Lon(), pickup.Lat() + tt.km/111.3})
		mongotest.Insert(t, r.tripColl, trip)
	}

	if count, err := r.GetActiveTripRequests(context.Background(), pickup); err != nil || count != 3 {
		t.Fatalf("got %d active requests (err: %v), want 3", count, err)
	}
}

func TestGetStaleSearchingTrips(t *testing.T) {
	r := NewTripRepository(mongotest.Database(t))
	cutoff := time.Now().Add(-10 * time.Minute)

	stale := newTrip(types.TripStatusSearching)
	stale.CreatedAt = cutoff.Add(-time.Minute)
	matched := newTrip(types.TripStatusMatched)
	matched.CreatedAt = stale.CreatedAt
	mongotest.Insert(t, r.tripColl, stale, matched, newTrip(types.TripStatusSearching))

	trips, err := r.GetStaleSearchingTrips(context.Background(), cutoff)
	if err != nil || len(trips) != 1 || trips[0].ID != stale.ID {
		t.Fatalf("got %+v (err: %v), want only the stale trip", trips, err)
	}
}

func TestTripHistoryAndLastUnratedTrip(t *testing.T) {
	ctx, r := context.Background(), NewTripRepository(mongotest.Database(t))

	older, newer, cancelled := newTrip(types.TripStatusCompleted), newTrip(types.TripStatusCompleted), newTrip(types.TripStatusCancelled)
	older.CreatedAt = time.Now().Add(-time.Hour)
	newer.UserID, newer.DriverID, cancelled.UserID = older.UserID, older.DriverID, older.UserID
	cancelled.CreatedAt = time.Now().Add(time.Minute)
	mongotest.Insert(t, r.tripColl, older, newer, cancelled, newTrip(types.TripStatusCompleted))

	for name, id := range map[string]bson.ObjectID{"rider": older.UserID, "driver": older.DriverID} {
		trips, err := r.GetUserTripHistory(ctx, id.Hex())
		if err != nil || len(trips) != 2 || trips[0].ID != newer.ID || trips[1].ID != older.ID {
			t.Fatalf("%s history = %+v (err: %v), want the newer and older trips", name, trips, err)
		}
	}

	last, err := r.GetLastUnratedTrip(ctx, older.UserID.Hex())
	if err != nil || last == nil || last.ID != newer.ID {
		t.Fatalf("got %+v (err: %v), want the newer trip", last, err)
	}

	// Only the latest trip has to be rated
	if _, _, err := r.UpdateTrip(ctx, newer.ID.Hex(), &TripUpdateData{Rating: 4}); err != nil {
		t.Fatalf("failed to rate trip: %v", err)
	}
	for name, id := range map[string]bson.ObjectID{"rated": older.UserID, "new rider": bson.NewObjectID()} {
		if last, err := r.GetLastUnratedTrip(ctx, id.Hex()); last != nil || err != nil {
			t.Fatalf("%s: got %+v (err: %v), want no trip", name, last, err)
		}
	}
}
