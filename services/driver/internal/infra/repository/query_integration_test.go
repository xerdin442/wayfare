//go:build integration

package repo

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/mongotest"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// addDriver stores a driver that can take trips, after applying edit.
func addDriver(t *testing.T, r *DriverRepository, edit func(*models.DriverModel)) string {
	t.Helper()

	id := bson.NewObjectID()
	driver := models.DriverModel{
		ID: id, Email: id.Hex() + "@example.com", VerificationPhotos: []string{}, IsVerified: true,
		CarPackage: types.PackageSedan, Tier: types.TierBronze, Status: types.DriverStatusOnline,
		TransferRecipientCode: "rcp_" + id.Hex(),
	}
	if edit != nil {
		edit(&driver)
	}
	mongotest.Insert(t, r.driverColl, driver)
	return id.Hex()
}

func getDriver(t *testing.T, r *DriverRepository, id string) *models.DriverModel {
	t.Helper()
	driver, err := r.GetDriverByID(context.Background(), id)
	if err != nil {
		t.Fatalf("failed to get driver: %v", err)
	}
	return driver
}

func TestCreateDriverAccountRoundTrip(t *testing.T) {
	ctx, r := context.Background(), NewDriverRepository(mongotest.Database(t))
	id := bson.NewObjectID().Hex()
	signup := &pb.SignupDriverRequest{
		DriverId: id, Name: "Driver", Email: "driver@example.com", Password: "a-password",
		VerificationPhotos: []string{"photo"}, TransferRecipientCode: "rcp_1",
	}

	if _, err := r.CreateDriverAccount(ctx, signup); err != nil {
		t.Fatalf("failed to create driver: %v", err)
	}
	driver, err := r.GetDriverByEmail(ctx, "driver@example.com")
	if err != nil || driver == nil {
		t.Fatalf("failed to get driver by email: %+v, %v", driver, err)
	}
	if driver.ID.Hex() != id || driver.IsVerified || driver.Tier != types.TierBronze || driver.Status != types.DriverStatusOffline {
		t.Fatalf("unexpected new driver: %+v", driver)
	}

	signup.DriverId = ""
	if _, err := r.CreateDriverAccount(ctx, signup); !errors.Is(err, util.ErrEmailTaken) {
		t.Fatalf("expected ErrEmailTaken, got %v", err)
	}
	if _, err := r.GetDriverByID(ctx, bson.NewObjectID().Hex()); !errors.Is(err, util.ErrDocumentNotFound) {
		t.Fatalf("expected ErrDocumentNotFound, got %v", err)
	}
	if missing, err := r.GetDriverByEmail(ctx, "nobody@example.com"); missing != nil || err != nil {
		t.Fatalf("expected no driver and no error, got %+v and %v", missing, err)
	}
}

func TestGetEligibleDriverIDsFiltersAndKeepsOrder(t *testing.T) {
	r := NewDriverRepository(mongotest.Database(t))

	far, near := addDriver(t, r, nil), addDriver(t, r, nil)
	ids := []string{
		near,
		addDriver(t, r, func(d *models.DriverModel) { d.Status = types.DriverStatusBusy }),
		addDriver(t, r, func(d *models.DriverModel) { d.IsVerified = false }),
		addDriver(t, r, func(d *models.DriverModel) { d.CarPackage = types.PackageSUV }),
		addDriver(t, r, func(d *models.DriverModel) { d.OutstandingReturns = 1 }),
		"not-an-id",
		far,
	}

	got, err := r.GetEligibleDriverIDs(context.Background(), ids, types.PackageSedan)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{near, far}; !slices.Equal(got, want) {
		t.Fatalf("eligible = %v, want %v", got, want)
	}
}

func TestUpdateDriverDetailsCreditsTripOnce(t *testing.T) {
	r := NewDriverRepository(mongotest.Database(t))
	id := addDriver(t, r, func(d *models.DriverModel) { d.Status = types.DriverStatusBusy })
	credit := &DriverUpdateData{
		TripID: bson.NewObjectID().Hex(), TripCountUpdate: true, BalanceDelta: 370_000, ReturnsDelta: 5_000, Status: types.DriverStatusOnline,
	}

	for _, err := range mongotest.Concurrently(10, func(int) error {
		return r.UpdateDriverDetails(context.Background(), id, credit)
	}) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	d := getDriver(t, r, id)
	if d.AvailableBalance != 370_000 || d.PendingReturns != 5_000 || d.TotalCompletedTrips != 1 || d.Status != types.DriverStatusOnline {
		t.Fatalf("expected one credit, got %+v", d)
	}
}

func TestUpdateDriverDetailsKeepsRecentCreditedTrips(t *testing.T) {
	r := NewDriverRepository(mongotest.Database(t))

	trips := make([]bson.ObjectID, maxCreditedTrips)
	for i := range trips {
		trips[i] = bson.NewObjectID()
	}
	id := addDriver(t, r, func(d *models.DriverModel) { d.CreditedTrips = trips })

	latest := bson.NewObjectID()
	if err := r.UpdateDriverDetails(context.Background(), id, &DriverUpdateData{TripID: latest.Hex(), BalanceDelta: 100}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := getDriver(t, r, id).CreditedTrips, append(slices.Clone(trips[1:]), latest); !slices.Equal(got, want) {
		t.Fatalf("expected the oldest trip to be replaced by the latest, got %d trips", len(got))
	}
}

func TestBatchResetBalances(t *testing.T) {
	r := NewDriverRepository(mongotest.Database(t))

	type balances struct{ available, payout, returns, outstanding int64 }
	tests := []struct {
		name          string
		before, after balances
	}{
		{"moves earnings to payout", balances{available: 200_001}, balances{payout: 200_001}},
		{"adds to an unpaid payout", balances{available: 300_000, payout: 50_000}, balances{payout: 350_000}},
		{"keeps earnings at the threshold", balances{available: 200_000}, balances{available: 200_000}},
		{"takes returns from earnings", balances{available: 500_000, returns: 100_000}, balances{payout: 400_000}},
		{"stays under the threshold after returns", balances{available: 250_000, returns: 100_000}, balances{available: 150_000}},
		{"carries the shortfall over", balances{available: 100_000, returns: 160_000, outstanding: 5_000}, balances{outstanding: 65_000}},
		{"does nothing without activity", balances{}, balances{}},
	}

	ids := make([]string, len(tests))
	for i, tt := range tests {
		ids[i] = addDriver(t, r, func(d *models.DriverModel) {
			d.AvailableBalance, d.PendingPayout = tt.before.available, tt.before.payout
			d.PendingReturns, d.OutstandingReturns = tt.before.returns, tt.before.outstanding
		})
	}

	if err := r.BatchResetBalances(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := getDriver(t, r, ids[i])
			got := balances{d.AvailableBalance, d.PendingPayout, d.PendingReturns, d.OutstandingReturns}
			if got != tt.after {
				t.Fatalf("balances = %+v, want %+v", got, tt.after)
			}
		})
	}
}

func TestPayoutIsConfirmedAndReversedOnce(t *testing.T) {
	ctx, r := context.Background(), NewDriverRepository(mongotest.Database(t))
	id := addDriver(t, r, func(d *models.DriverModel) { d.PendingPayout = 500_000 })

	// Drivers created before payouts were numbered have no payout_seq
	driverID, _ := bson.ObjectIDFromHex(id)
	if _, err := r.driverColl.UpdateOne(ctx, bson.M{"_id": driverID}, bson.M{"$unset": bson.M{"payout_seq": ""}}); err != nil {
		t.Fatalf("failed to prepare driver: %v", err)
	}

	requirePayout := func(step string, pending, seq int64) {
		t.Helper()
		if d := getDriver(t, r, id); d.PendingPayout != pending || d.PayoutSeq != seq {
			t.Fatalf("%s: pending_payout = %d and payout_seq = %d, want %d and %d", step, d.PendingPayout, d.PayoutSeq, pending, seq)
		}
	}
	confirm := func(seq int64) {
		t.Helper()
		for range 2 {
			if err := r.ConfirmPayout(ctx, &PayoutConfirmation{DriverID: id, Amount: 400_000, PayoutSeq: &seq}); err != nil {
				t.Fatalf("failed to confirm payout: %v", err)
			}
		}
	}

	confirm(0)
	requirePayout("confirmed", 100_000, 1) // earnings added after the transfer stay

	for range 2 {
		if err := r.RestorePayout(ctx, &PayoutReversal{DriverID: id, Amount: 400_000, Reference: "txn-1"}); err != nil {
			t.Fatalf("failed to restore payout: %v", err)
		}
	}
	requirePayout("reversed", 500_000, 1)

	confirm(1)
	requirePayout("paid again", 100_000, 2)
}

func TestPayoutsWithoutDriverIDUseRecipientCode(t *testing.T) {
	ctx, r := context.Background(), NewDriverRepository(mongotest.Database(t))
	id := addDriver(t, r, func(d *models.DriverModel) { d.TransferRecipientCode, d.PendingPayout = "rcp_1", 500_000 })
	other := addDriver(t, r, func(d *models.DriverModel) { d.PendingPayout = 500_000 })

	if err := r.ConfirmPayout(ctx, &PayoutConfirmation{RecipientCode: "rcp_1", Amount: 200_000}); err != nil {
		t.Fatalf("failed to confirm payout: %v", err)
	}
	if got := getDriver(t, r, id).PendingPayout; got != 300_000 {
		t.Fatalf("pending_payout = %d after confirming, want 300000", got)
	}

	if err := r.ResetPendingPayout(ctx, "rcp_1"); err != nil {
		t.Fatalf("failed to reset payout: %v", err)
	}
	if got := getDriver(t, r, id).PendingPayout; got != 0 {
		t.Fatalf("pending_payout = %d after resetting, want 0", got)
	}

	// Only the driver who is still owed money is paid by the next run
	drivers, err := r.GetDriversForPayout(ctx)
	if err != nil {
		t.Fatalf("failed to get drivers for payout: %v", err)
	}
	if len(drivers) != 1 || drivers[0].ID.Hex() != other || drivers[0].PendingPayout != 500_000 {
		t.Fatalf("expected only the unpaid driver, got %+v", drivers)
	}
}
