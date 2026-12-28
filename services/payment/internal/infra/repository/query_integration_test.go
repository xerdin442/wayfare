//go:build integration

package repo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/mongotest"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func getTransaction(t *testing.T, r *PaymentRepository, id string) *models.TransactionModel {
	t.Helper()
	txn, err := r.GetTransactionByID(context.Background(), id)
	if err != nil {
		t.Fatalf("failed to get transaction: %v", err)
	}
	return txn
}

func createTransaction(t *testing.T, r *PaymentRepository, data CreateTransactionData) string {
	t.Helper()
	id, err := r.CreateTransaction(context.Background(), &data)
	if err != nil {
		t.Fatalf("failed to create transaction: %v", err)
	}
	return id
}

func claimPayouts(t *testing.T, r *PaymentRepository, payouts ...CreateTransactionData) []string {
	t.Helper()
	ids, err := r.CreatePayoutTransactions(context.Background(), payouts)
	if err != nil {
		t.Fatalf("failed to claim payouts: %v", err)
	}
	return ids
}

func payout(driverID string, seq int64) CreateTransactionData {
	return CreateTransactionData{
		DriverID: driverID, DriverRecipientCode: "rcp_" + driverID, Amount: 490_000, TransferFee: 10_000, PayoutSeq: seq,
	}
}

func TestRideFareTransactionLifecycle(t *testing.T) {
	ctx, r := context.Background(), NewPaymentRepository(mongotest.Database(t))
	tripID, riderID := bson.NewObjectID().Hex(), bson.NewObjectID().Hex()

	id := createTransaction(t, r, CreateTransactionData{
		TripID: tripID, Amount: 500_000, ExpectedAmount: 520_000, Type: types.TransactionRideFare,
		UserID: riderID, TripRating: 5, RiderComment: "Smooth ride",
	})
	txn := getTransaction(t, r, id)
	if txn.TripID.Hex() != tripID || txn.Amount != 500_000 || txn.ExpectedAmount != 520_000 || txn.Status != types.PaymentStatusPending {
		t.Fatalf("stored transaction differs: %+v", txn)
	}
	if txn.UserID.Hex() != riderID || txn.TripRating != 5 || txn.RiderComment != "Smooth ride" {
		t.Fatalf("stored rating differs: %+v", txn)
	}
	if paid, err := r.HasSuccessfulTransaction(ctx, tripID); paid || err != nil {
		t.Fatalf("a pending transaction counted as paid (err: %v)", err)
	}

	if err := r.SetCheckoutSession(ctx, id, types.ProviderPaystack, "https://checkout.example"); err != nil {
		t.Fatalf("failed to store checkout session: %v", err)
	}
	if err := r.UpdateTransaction(ctx, id, types.PaymentStatusSuccess, types.ProviderPaystack); err != nil {
		t.Fatalf("failed to settle transaction: %v", err)
	}
	txn = getTransaction(t, r, id)
	if txn.Status != types.PaymentStatusSuccess || txn.CheckoutURL != "https://checkout.example" || txn.Provider != types.ProviderPaystack {
		t.Fatalf("settled transaction differs: %+v", txn)
	}
	if paid, err := r.HasSuccessfulTransaction(ctx, tripID); !paid || err != nil {
		t.Fatalf("the trip doesn't count as paid (err: %v)", err)
	}

	// A settled transaction can't be checked out again
	if err := r.SetCheckoutSession(ctx, id, types.ProviderFlutterwave, "https://other.example"); !errors.Is(err, util.ErrDocumentNotFound) {
		t.Fatalf("expected ErrDocumentNotFound, got %v", err)
	}
}

func TestGetTransactionByFilterIDReturnsNewestPendingCheckout(t *testing.T) {
	ctx, r := context.Background(), NewPaymentRepository(mongotest.Database(t))
	driverID, tripID := bson.NewObjectID(), bson.NewObjectID()
	now := time.Now()

	newest, returns := bson.NewObjectID(), bson.NewObjectID()
	mongotest.Insert(t, r.txnColl,
		models.TransactionModel{ID: newest, TripID: tripID, Type: types.TransactionRideFare, Status: types.PaymentStatusPending, CreatedAt: now.Add(-time.Minute)},
		models.TransactionModel{ID: bson.NewObjectID(), TripID: tripID, Type: types.TransactionRideFare, Status: types.PaymentStatusPending, CreatedAt: now.Add(-time.Hour)},
		models.TransactionModel{ID: bson.NewObjectID(), TripID: tripID, Type: types.TransactionRideFare, Status: types.PaymentStatusFailed, CreatedAt: now},
		models.TransactionModel{ID: returns, DriverID: driverID, Type: types.TransactionReturns, Status: types.PaymentStatusPending, CreatedAt: now.Add(-time.Hour)},
		models.TransactionModel{ID: bson.NewObjectID(), DriverID: driverID, Type: types.TransactionPayout, Status: types.PaymentStatusPending, CreatedAt: now},
	)

	for name, tt := range map[string]struct{ filterID, want bson.ObjectID }{
		"trip":           {tripID, newest},
		"driver returns": {driverID, returns},
	} {
		t.Run(name, func(t *testing.T) {
			txn, err := r.GetTransactionByFilterID(ctx, tt.filterID.Hex())
			if err != nil || txn == nil || txn.ID != tt.want {
				t.Fatalf("got %+v (err: %v), want transaction %s", txn, err, tt.want.Hex())
			}
		})
	}
	if txn, err := r.GetTransactionByFilterID(ctx, bson.NewObjectID().Hex()); txn != nil || err != nil {
		t.Fatalf("expected no transaction and no error, got %+v and %v", txn, err)
	}
}

func TestCreateTransactionRejectsMismatchedType(t *testing.T) {
	r := NewPaymentRepository(mongotest.Database(t))

	for name, data := range map[string]CreateTransactionData{
		"trip with returns":     {TripID: bson.NewObjectID().Hex(), Type: types.TransactionReturns},
		"driver with ride fare": {DriverID: bson.NewObjectID().Hex(), Type: types.TransactionRideFare},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := r.CreateTransaction(context.Background(), &data); err == nil {
				t.Fatal("expected the transaction to be rejected")
			}
		})
	}
	if count, err := r.txnColl.CountDocuments(context.Background(), bson.M{}); count != 0 || err != nil {
		t.Fatalf("%d transactions were stored (err: %v)", count, err)
	}
}

func TestPayoutIsClaimedUntilItFails(t *testing.T) {
	ctx, r := context.Background(), NewPaymentRepository(mongotest.Database(t))
	first, second := bson.NewObjectID().Hex(), bson.NewObjectID().Hex()

	id := claimPayouts(t, r, payout(first, 0))[0]
	txn := getTransaction(t, r, id)
	if txn.PayoutSeq == nil || *txn.PayoutSeq != 0 || txn.TransferFee != 10_000 || txn.DriverID.Hex() != first {
		t.Fatalf("stored payout differs: %+v", txn)
	}

	requireClaimed := func(state string) {
		t.Helper()
		if ids := claimPayouts(t, r, payout(first, 0)); ids[0] != "" {
			t.Fatalf("a %s payout was claimed again", state)
		}
	}

	// A claimed payout doesn't hold up the others in the batch
	ids := claimPayouts(t, r, payout(first, 0), payout(second, 0))
	if ids[0] != "" || ids[1] == "" {
		t.Fatalf("claims = %q, want only the second", ids)
	}
	if getTransaction(t, r, ids[1]).DriverID.Hex() != second {
		t.Fatal("the second payout was claimed for another driver")
	}
	if err := r.UpdateTransaction(ctx, id, types.PaymentStatusSuccess, types.ProviderPaystack); err != nil {
		t.Fatalf("failed to settle payout: %v", err)
	}
	requireClaimed("paid")

	if err := r.MarkPayoutReversed(ctx, id, types.ProviderPaystack); err != nil {
		t.Fatalf("failed to reverse payout: %v", err)
	}
	if getTransaction(t, r, id).ReversedAt == nil {
		t.Fatal("the reversal was not recorded")
	}
	requireClaimed("reversed")

	// The reversed money goes out under the next number, and a failed payout can be retried
	next := claimPayouts(t, r, payout(first, 1))
	if next[0] == "" {
		t.Fatal("the next payout was not claimed")
	}
	if err := r.UpdateBatchTransactions(ctx, next, types.PaymentStatusFailed, types.ProviderPaystack); err != nil {
		t.Fatalf("failed to fail payout: %v", err)
	}
	if ids := claimPayouts(t, r, payout(first, 1)); ids[0] == "" {
		t.Fatal("a failed payout can't be retried")
	}
}

func TestConcurrentRunsClaimPayoutOnce(t *testing.T) {
	r := NewPaymentRepository(mongotest.Database(t))
	driverID := bson.NewObjectID().Hex()

	ids := make([]string, 10)
	for _, err := range mongotest.Concurrently(len(ids), func(i int) error {
		claimed, err := r.CreatePayoutTransactions(context.Background(), []CreateTransactionData{payout(driverID, 3)})
		if err == nil {
			ids[i] = claimed[0]
		}
		return err
	}) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	claimed := 0
	for _, id := range ids {
		if id != "" {
			claimed++
		}
	}
	if claimed != 1 {
		t.Fatalf("the payout was claimed %d times", claimed)
	}
}

func TestFailedPayoutBatchReleasesItsClaims(t *testing.T) {
	ctx, db := context.Background(), mongotest.Database(t)
	r := NewPaymentRepository(db)

	// Make the database reject one payout of the batch
	if err := db.RunCommand(ctx, bson.D{
		{Key: "collMod", Value: "transactions"},
		{Key: "validator", Value: bson.M{"amount": bson.M{"$lt": 1_000_000}}},
	}).Err(); err != nil {
		t.Fatalf("failed to change validator: %v", err)
	}
	rejected := payout(bson.NewObjectID().Hex(), 0)
	rejected.Amount = 2_000_000

	if _, err := r.CreatePayoutTransactions(ctx, []CreateTransactionData{payout(bson.NewObjectID().Hex(), 0), rejected}); err == nil {
		t.Fatal("expected the batch to fail")
	}
	if count, err := r.txnColl.CountDocuments(ctx, bson.M{}); count != 0 || err != nil {
		t.Fatalf("%d payouts still look in flight (err: %v)", count, err)
	}
}

func TestPayoutQueriesFilterByRecipientStatusAndAge(t *testing.T) {
	ctx, r := context.Background(), NewPaymentRepository(mongotest.Database(t))

	pending, failed, old := bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID()
	for id, txn := range map[bson.ObjectID]models.TransactionModel{
		pending:            {DriverRecipientCode: "rcp_1", Status: types.PaymentStatusPending, CreatedAt: time.Now()},
		failed:             {DriverRecipientCode: "rcp_1", Status: types.PaymentStatusFailed, CreatedAt: time.Now().Add(-4 * time.Hour)},
		old:                {DriverRecipientCode: "rcp_1", Status: types.PaymentStatusSuccess, CreatedAt: time.Now().Add(-6 * time.Hour)},
		bson.NewObjectID(): {DriverRecipientCode: "rcp_2", Status: types.PaymentStatusPending, CreatedAt: time.Now()},
	} {
		txn.ID, txn.Type = id, types.TransactionPayout
		mongotest.Insert(t, r.txnColl, txn)
	}

	inFlight, err := r.GetPendingPayoutTransactions(ctx, []string{"rcp_1", "rcp_3"})
	if err != nil {
		t.Fatalf("failed to get pending payouts: %v", err)
	}
	if len(inFlight) != 1 || inFlight[0].ID != pending {
		t.Fatalf("expected only the pending payout, got %+v", inFlight)
	}

	recent, err := r.GetRecentPayoutTransactions(ctx, "rcp_1")
	if err != nil {
		t.Fatalf("failed to get recent payouts: %v", err)
	}
	if len(recent) != 2 {
		t.Fatalf("expected the 2 payouts of the last 5 hours, got %d", len(recent))
	}
	for _, txn := range recent {
		if txn.ID == old {
			t.Fatal("an old payout counted as recent")
		}
	}
}
