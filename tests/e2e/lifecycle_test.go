//go:build e2e

// Package e2e runs whole user journeys against the real services and infrastructure.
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
	"golang.org/x/crypto/bcrypt"
)

const (
	accountPassword = "e2e-account-password"
	riderEmail      = "rider@example.com"
	driverEmail     = "driver@example.com"
	recipientCode   = "RCP_e2e"
)

// Expected amounts in kobo, worked out by hand from the seeded pricing.
const (
	rideFare       = 350_000 // 50,000 base + 10 km at 20,000 + 20 min at 5,000
	driverTip      = 20_000  // 200 naira
	driverEarnings = 265_000 // 70% of the fare for a bronze driver, plus the tip
	transferFee    = 1_000
	transferAmount = driverEarnings - transferFee
)

var (
	pickup      = types.Coordinate{Latitude: 6.5244, Longitude: 3.3792, Address: "Yaba"}
	destination = types.Coordinate{Latitude: 6.4541, Longitude: 3.3947, Address: "Lagos Island"}
)

func TestCardTripFromPreviewToDriverPayout(t *testing.T) {
	providers := startProviders(t)
	s := startStack(t, providers.port)
	driverID := s.seed()

	rider := s.login(types.RoleRider, riderEmail)
	driver := s.login(types.RoleDriver, driverEmail)
	s.waitForDriver(driverID, "the driver to be online", func(d *models.DriverModel) bool {
		return d.Status == types.DriverStatusOnline
	})

	// Preview and request the trip
	var preview struct {
		RideFares []types.RideFare `json:"rideFares"`
	}
	rider.request(s, http.MethodPost, "/api/v1/trip/preview", contracts.PreviewTripRequest{
		Pickup: &pickup, Destination: &destination,
	}, &preview)
	if len(preview.RideFares) != 1 || preview.RideFares[0].Amount != rideFare {
		t.Fatalf("expected one fare of %d, got %+v", rideFare, preview.RideFares)
	}

	driver.send(messaging.DriverCmdLocationUpdate, contracts.DriverLocationUpdateRequest{Coords: pickup})
	// Location updates get no reply. Messages are handled in order, so a reply to a later
	// one means the location has been stored.
	driver.send("e2e.unknown", nil)
	driver.expect(contracts.WebsocketErrorType, nil)

	var started struct {
		TripID string `json:"tripId"`
	}
	rider.request(s, http.MethodPost, "/api/v1/trip/start", contracts.StartTripRequest{
		RideFareId: preview.RideFares[0].ID,
	}, &started)
	trip := contracts.TripUpdateRequest{Trip: types.Trip{ID: started.TripID}}

	// The driver accepts and completes the ride
	var offer types.Trip
	driver.expect(messaging.DriverEventTripRequest, &offer)
	if offer.ID != started.TripID {
		t.Fatalf("driver was offered trip %s, expected %s", offer.ID, started.TripID)
	}
	driver.send(messaging.DriverCmdTripAccept, contracts.DriverTripActionRequest{Trip: offer})

	var assigned contracts.DriverAssignedResponse
	rider.expect(messaging.TripEventDriverAssigned, &assigned)
	if assigned.Driver.ID != driverID.Hex() {
		t.Fatalf("rider was assigned driver %s, expected %s", assigned.Driver.ID, driverID.Hex())
	}
	s.waitForTrip(started.TripID, types.TripStatusMatched)

	driver.send(messaging.DriverCmdTripPickup, trip)
	rider.expect(messaging.TripEventDriverArrival, nil)

	driver.send(messaging.DriverCmdStartTrip, trip)
	rider.expect(messaging.TripCmdStarted, nil)
	s.waitForTrip(started.TripID, types.TripStatusActive)

	driver.send(messaging.DriverCmdEndTrip, trip)
	rider.expect(messaging.TripEventPaymentRequired, nil)
	s.waitForTrip(started.TripID, types.TripStatusAwaitingPayment)

	// The rider pays by card, with a tip and a rating
	var checkout struct {
		CheckoutURL string `json:"checkoutUrl"`
	}
	rider.request(s, http.MethodPost, "/api/v1/trip/"+started.TripID+"/pay", contracts.InitiateCheckoutRequest{
		Email: riderEmail, TripRating: 5, RiderComment: "Smooth ride", DriverTip: driverTip / 100,
	}, &checkout)

	checkouts := providers.sentCheckouts()
	if len(checkouts) != 1 || checkouts[0].Amount != rideFare+driverTip {
		t.Fatalf("expected one checkout of %d, got %+v", rideFare+driverTip, checkouts)
	}
	if checkout.CheckoutURL != "https://checkout.example/"+checkouts[0].Reference {
		t.Fatalf("unexpected checkout URL %q", checkout.CheckoutURL)
	}

	// Paystack repeats webhooks, so every one of them is sent twice
	for range 2 {
		s.paystackWebhook("charge.success", map[string]any{
			"reference": checkouts[0].Reference,
			"status":    "success",
			"amount":    checkouts[0].Amount,
			"fees":      5_000,
			"metadata":  checkouts[0].Metadata,
		})
	}
	rider.expect(messaging.PaymentEventSuccess, nil)
	driver.expect(messaging.TripCmdCompleted, nil)

	completed := s.waitForTrip(started.TripID, types.TripStatusCompleted)
	if completed.Rating != 5 || completed.RiderComment != "Smooth ride" || completed.DriverTip != driverTip {
		t.Fatalf("the rating or tip was not stored: %+v", completed)
	}
	s.waitForDriver(driverID, "the driver to be credited", func(d *models.DriverModel) bool {
		return d.AvailableBalance == driverEarnings && d.TotalCompletedTrips == 1 && d.Status == types.DriverStatusOnline
	})

	eventually(t, "the trip's credit to be marked as sent", func() error {
		if trip := s.waitForTrip(started.TripID, types.TripStatusCompleted); trip.DriverCredit != nil {
			return fmt.Errorf("still owed %+v", *trip.DriverCredit)
		}
		return nil
	})

	// The trip service sends a credit again when it can't tell whether the first one was
	// delivered. The final checks would see a second credit
	s.publish(messaging.DriverCmdDetailsUpdate, messaging.DriverUpdateQueuePayload{
		DriverID: driverID.Hex(), TripID: started.TripID, Status: types.DriverStatusOnline,
		TripCountUpdate: true, RideFare: rideFare, Tip: driverTip, BalanceUpdate: true,
	})
	s.waitForEmptyQueues()

	// The nightly rollover makes the earnings payable, and the payout sends them once,
	// even if the job runs again before the transfer is confirmed
	s.runJob("rollover")
	s.waitForDriver(driverID, "the balance to roll over", func(d *models.DriverModel) bool {
		return d.AvailableBalance == 0 && d.PendingPayout == driverEarnings
	})
	s.runJob("payouts")
	s.runJob("payouts")

	first := s.waitForTransfer(providers, 1)
	s.confirmTransfer("success", first)
	s.waitForDriver(driverID, "the payout to be confirmed", func(d *models.DriverModel) bool {
		return d.PendingPayout == 0 && d.PayoutSeq == 1
	})

	// The bank sends the money back, so the next run pays it again
	s.confirmTransfer("reversed", first)
	s.waitForDriver(driverID, "the reversed payout to be restored", func(d *models.DriverModel) bool {
		return d.PendingPayout == driverEarnings
	})
	s.runJob("payouts")

	second := s.waitForTransfer(providers, 2)
	if second.Reference == first.Reference {
		t.Fatal("the second payout reused the first one's reference")
	}
	s.confirmTransfer("success", second)
	s.waitForDriver(driverID, "the second payout to be confirmed", func(d *models.DriverModel) bool {
		return d.PendingPayout == 0 && d.PayoutSeq == 2
	})

	// Nothing was paid, credited or dropped along the way that shouldn't have been
	s.waitForAnalytics(started.TripID)
	s.waitForEmptyQueues()
	s.requireNoDeadLetters()

	if transfers := providers.sentTransfers(); len(transfers) != 2 {
		t.Fatalf("expected 2 transfers, got %+v", transfers)
	}
	final := s.driver(driverID)
	if final.AvailableBalance != 0 || final.PendingPayout != 0 || final.TotalCompletedTrips != 1 || final.PayoutSeq != 2 {
		t.Fatalf("unexpected final driver state: %+v", final)
	}
}

// seed adds what support staff set up by hand, a region with pricing and a verified
// driver, plus a rider. It returns the driver's ID.
func (s *stack) seed() bson.ObjectID {
	s.t.Helper()

	password, err := bcrypt.GenerateFromPassword([]byte(accountPassword), bcrypt.MinCost)
	if err != nil {
		s.t.Fatalf("failed to hash password: %v", err)
	}

	now := time.Now()
	regionID, driverID := bson.NewObjectID(), bson.NewObjectID()
	for collection, document := range map[string]any{
		"regions": models.RegionModel{
			ID:   regionID,
			Name: "Lagos",
			Boundary: models.GeoPolygon{Type: "Polygon", Coordinates: orb.Polygon{{
				{3.0, 6.3}, {3.7, 6.3}, {3.7, 6.8}, {3.0, 6.8}, {3.0, 6.3},
			}}},
			CreatedAt: now, UpdatedAt: now,
		},
		// No after-hours fee, so the fare is the same at any time of day
		"pricing": models.PricingModel{
			RegionID: regionID, CarPackage: types.PackageSedan,
			BaseFee: 50_000, PerKm: 20_000, PerMinute: 5_000, MinFare: 100_000,
			CreatedAt: now, UpdatedAt: now,
		},
		"riders": models.RiderModel{
			Name: "Test Rider", Email: riderEmail, Phone: "08000000001", Password: string(password),
			CreatedAt: now, UpdatedAt: now,
		},
		"drivers": models.DriverModel{
			ID: driverID, Name: "Test Driver", Email: driverEmail, Phone: "08000000002", Password: string(password),
			VerificationPhotos: []string{"photo"}, IsVerified: true,
			CarPackage: types.PackageSedan, CarPlate: "LAG-001", CarModel: "Corolla", CarColor: "Blue",
			TransferRecipientCode: recipientCode, Tier: types.TierBronze, Status: types.DriverStatusOffline,
			CreatedAt: now, UpdatedAt: now,
		},
	} {
		if _, err := s.db.Collection(collection).InsertOne(context.Background(), document); err != nil {
			s.t.Fatalf("failed to seed %s: %v", collection, err)
		}
	}

	return driverID
}

func (u *user) request(s *stack, method, path string, body, out any) {
	u.t.Helper()
	s.call(method, path, u.auth, body, out)
}

func (s *stack) driver(id bson.ObjectID) *models.DriverModel {
	s.t.Helper()

	var driver models.DriverModel
	if err := s.db.Collection("drivers").FindOne(context.Background(), bson.M{"_id": id}).Decode(&driver); err != nil {
		s.t.Fatalf("failed to load driver: %v", err)
	}
	return &driver
}

func (s *stack) waitForDriver(id bson.ObjectID, what string, ready func(*models.DriverModel) bool) {
	s.t.Helper()

	eventually(s.t, what, func() error {
		if d := s.driver(id); !ready(d) {
			return fmt.Errorf("status=%s available=%d pending=%d payout_seq=%d trips=%d",
				d.Status, d.AvailableBalance, d.PendingPayout, d.PayoutSeq, d.TotalCompletedTrips)
		}
		return nil
	})
}

func (s *stack) waitForTrip(id string, status types.TripStatus) *models.TripModel {
	s.t.Helper()

	tripID, err := bson.ObjectIDFromHex(id)
	if err != nil {
		s.t.Fatalf("invalid trip ID %q: %v", id, err)
	}

	var trip models.TripModel
	eventually(s.t, "trip to be "+string(status), func() error {
		trip = models.TripModel{}
		if err := s.db.Collection("trips").FindOne(context.Background(), bson.M{"_id": tripID}).Decode(&trip); err != nil {
			return err
		}
		if trip.Status != status {
			return fmt.Errorf("trip is %s", trip.Status)
		}
		return nil
	})
	return &trip
}

// waitForTransfer returns the nth transfer sent to Paystack.
func (s *stack) waitForTransfer(p *providers, n int) contracts.TransferDetails {
	s.t.Helper()

	var transfer contracts.TransferDetails
	eventually(s.t, fmt.Sprintf("transfer %d", n), func() error {
		transfers := p.sentTransfers()
		if len(transfers) < n {
			return fmt.Errorf("%d transfers were sent", len(transfers))
		}
		transfer = transfers[n-1]
		return nil
	})
	if transfer.Amount != transferAmount || transfer.Recipient != recipientCode {
		s.t.Fatalf("expected %d to %s, got %+v", transferAmount, recipientCode, transfer)
	}
	return transfer
}

func (s *stack) confirmTransfer(status string, transfer contracts.TransferDetails) {
	s.t.Helper()

	for range 2 {
		s.paystackWebhook("transfer."+status, map[string]any{
			"reference": transfer.Reference,
			"status":    status,
			"amount":    transfer.Amount,
			"recipient": map[string]any{"recipient_code": transfer.Recipient},
		})
	}
}

// waitForAnalytics checks that the completed trip reached ClickHouse exactly once.
func (s *stack) waitForAnalytics(tripID string) {
	s.t.Helper()

	eventually(s.t, "the completed trip in analytics", func() error {
		var count uint64
		if err := s.analytics.QueryRow(context.Background(),
			"SELECT count() FROM trip_events WHERE trip_id = ? AND trip_status = 'completed'", tripID,
		).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("found %d rows", count)
		}
		return nil
	})
}

// waitForEmptyQueues lets the services finish their work before the final checks.
func (s *stack) waitForEmptyQueues() {
	s.t.Helper()

	ch, err := s.broker.Channel()
	if err != nil {
		s.t.Fatalf("failed to open channel: %v", err)
	}
	defer ch.Close()

	eventually(s.t, "the queues to be empty", func() error {
		for _, queue := range []messaging.AmqpQueue{
			messaging.PaymentQueue, messaging.TripUpdateQueue, messaging.DriverUpdateQueue, messaging.AnalyticsQueue,
		} {
			state, err := ch.QueueDeclarePassive(string(queue), true, false, false, false, nil)
			if err != nil {
				return err
			}
			if state.Messages > 0 {
				return fmt.Errorf("%s has %d messages", queue, state.Messages)
			}
		}
		return nil
	})
}
