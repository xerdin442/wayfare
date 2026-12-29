//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/types"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Not whole naira, because Flutterwave amounts are decimals
const outstandingReturns = 123_456

func TestFlutterwaveTakesPaymentsWhilePaystackIsDown(t *testing.T) {
	providers := startProviders(t)
	providers.paystackDown = true
	s := startStack(t, providers.port)

	driverID := s.seed()
	tripID := s.seedUnpaidTrip(driverID)

	rider := s.login(types.RoleRider, riderEmail)
	driver := s.login(types.RoleDriver, driverEmail)

	// The rider's checkout falls back to Flutterwave
	reference := s.payWithFlutterwave(providers, 1, rider, "/api/v1/trip/"+tripID+"/pay", contracts.InitiateCheckoutRequest{
		Email: riderEmail, TripRating: 5, RiderComment: "Smooth ride", DriverTip: driverTip / 100,
	}, (rideFare+driverTip)/100)
	if attempts := len(providers.sentCheckouts()); attempts != 3 {
		t.Fatalf("Paystack was tried %d times, expected 3", attempts)
	}

	rider.expect(messaging.PaymentEventSuccess, nil)
	driver.expect(messaging.TripCmdCompleted, nil)
	if trip := s.waitForTrip(tripID, types.TripStatusCompleted); trip.Rating != 5 || trip.RiderComment != "Smooth ride" || trip.DriverTip != driverTip {
		t.Fatalf("the rating or tip was not stored: %+v", trip)
	}
	s.waitForDriver(driverID, "the driver to be credited", func(d *models.DriverModel) bool {
		return d.AvailableBalance == driverEarnings && d.TotalCompletedTrips == 1
	})
	s.requireSettled(reference, rideFare+driverTip)

	// Returns go straight to Flutterwave now that Paystack is known to be down
	if _, err := s.db.Collection("drivers").UpdateOne(context.Background(), bson.M{"_id": driverID},
		bson.M{"$set": bson.M{"outstanding_returns": int64(outstandingReturns)}}); err != nil {
		t.Fatalf("failed to set outstanding returns: %v", err)
	}
	reference = s.payWithFlutterwave(providers, 2, driver, "/api/v1/driver/returns/pay", contracts.InitiateCheckoutRequest{
		Email: driverEmail,
	}, 1234.56)
	driver.expect(messaging.PaymentEventSuccess, nil)
	s.waitForDriver(driverID, "the returns to be cleared", func(d *models.DriverModel) bool {
		return d.OutstandingReturns == 0
	})
	s.requireSettled(reference, outstandingReturns)
	if attempts := len(providers.sentCheckouts()); attempts != 3 {
		t.Fatalf("Paystack was tried again while marked as unavailable, %d attempts in total", attempts)
	}

	s.waitForEmptyQueues()
	s.requireNoDeadLetters()
	if d := s.driver(driverID); d.AvailableBalance != driverEarnings || d.TotalCompletedTrips != 1 {
		t.Fatalf("a repeated webhook credited the driver again: %+v", d)
	}
}

// seedUnpaidTrip adds a trip that the driver has completed and the rider hasn't paid for.
func (s *stack) seedUnpaidTrip(driverID bson.ObjectID) string {
	s.t.Helper()

	var rider models.RiderModel
	if err := s.db.Collection("riders").FindOne(context.Background(), bson.M{"email": riderEmail}).Decode(&rider); err != nil {
		s.t.Fatalf("failed to load rider: %v", err)
	}

	point := func(c types.Coordinate) models.GeoPoint {
		return models.GeoPoint{Type: "Point", Coordinates: orb.Point{c.Longitude, c.Latitude}}
	}
	now := time.Now()
	trip := models.TripModel{
		ID: bson.NewObjectID(), UserID: rider.ID, DriverID: driverID, Region: "Lagos",
		Status: types.TripStatusAwaitingPayment, RideFare: rideFare, CarPackage: types.PackageSedan,
		Route: models.RouteDetails{
			Pickup: point(pickup), Destination: point(destination),
			Addresses: []string{pickup.Address, destination.Address}, Distance: 10, Duration: 20,
		},
		StartedAt: now.Add(-20 * time.Minute), EndedAt: now, CreatedAt: now.Add(-30 * time.Minute), UpdatedAt: now,
	}
	if _, err := s.db.Collection("trips").InsertOne(context.Background(), trip); err != nil {
		s.t.Fatalf("failed to seed trip: %v", err)
	}
	return trip.ID.Hex()
}

// payWithFlutterwave opens the nth Flutterwave checkout and pays it. It returns the
// transaction's reference.
func (s *stack) payWithFlutterwave(p *providers, n int, u *user, path string, req contracts.InitiateCheckoutRequest, naira float64) string {
	s.t.Helper()

	var checkout struct {
		CheckoutURL string `json:"checkoutUrl"`
	}
	u.request(s, http.MethodPost, path, req, &checkout)

	checkouts := p.sentFlutterwaveCheckouts()
	if len(checkouts) != n || checkouts[n-1].Amount != naira {
		s.t.Fatalf("expected checkout %d to be for %.2f naira, got %+v", n, naira, checkouts)
	}
	paid := checkouts[n-1]
	if checkout.CheckoutURL != "https://flutterwave.example/"+paid.TxRef {
		s.t.Fatalf("unexpected checkout URL %q", checkout.CheckoutURL)
	}

	// Webhooks can be repeated
	for range 2 {
		s.flutterwaveWebhook(flutterwaveCharge(n, paid))
	}
	return paid.TxRef
}

func (s *stack) requireSettled(reference string, expectedAmount int64) {
	s.t.Helper()

	id, err := bson.ObjectIDFromHex(reference)
	if err != nil {
		s.t.Fatalf("invalid reference %q: %v", reference, err)
	}
	// The payment is settled just after the trip or driver is told about it
	eventually(s.t, "the payment to be settled", func() error {
		var txn models.TransactionModel
		if err := s.db.Collection("transactions").FindOne(context.Background(), bson.M{"_id": id}).Decode(&txn); err != nil {
			return err
		}
		if txn.Status != types.PaymentStatusSuccess || txn.Provider != types.ProviderFlutterwave || txn.ExpectedAmount != expectedAmount {
			return fmt.Errorf("transaction is %s by %s for %d", txn.Status, txn.Provider, txn.ExpectedAmount)
		}
		return nil
	})
}
