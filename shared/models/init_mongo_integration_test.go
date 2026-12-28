//go:build integration

package models

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xerdin442/wayfare/shared/mongotest"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const documentValidationFailure = 121

func requireRejected(t *testing.T, err error) {
	t.Helper()
	var serverErr mongo.ServerError
	if !errors.As(err, &serverErr) || !serverErr.HasErrorCode(documentValidationFailure) {
		t.Fatalf("expected the validator to reject the write, got %v", err)
	}
}

// legacyDriver is a driver as earlier versions stored it, with int32 amounts and
// without the fields added since.
func legacyDriver(email string) bson.M {
	return bson.M{
		"name": "Driver", "email": email, "phone": "08000000000", "password": "hash",
		"profile_picture": "", "verification_photos": bson.A{}, "is_verified": true,
		"car_package": "sedan", "car_plate": "LAG-1", "car_model": "Corolla", "car_color": "Blue",
		"current_rating": 0.0, "total_completed_trips": int32(0), "lifetime_rating_avg": 0.0,
		"available_balance": int32(0), "pending_payout": int32(0),
		"pending_returns": int32(0), "outstanding_returns": int32(0),
		"transfer_recipient_code": "rcp", "tier": "bronze", "status": "offline",
	}
}

func TestEnsureCollectionReplacesOutdatedValidator(t *testing.T) {
	ctx, db := context.Background(), mongotest.Database(t)

	// The first validators only accepted one integer width
	if err := db.CreateCollection(ctx, "drivers", options.CreateCollection().SetValidator(bson.M{
		"$jsonSchema": bson.M{"properties": bson.M{"available_balance": bson.M{"bsonType": "int"}}},
	})); err != nil {
		t.Fatalf("failed to create collection: %v", err)
	}
	coll := db.Collection("drivers")
	mongotest.Insert(t, coll, legacyDriver("driver@example.com"))

	credit := bson.M{"$inc": bson.M{"available_balance": int64(3_000_000_000)}}
	_, err := coll.UpdateOne(ctx, bson.M{}, credit)
	requireRejected(t, err)

	if _, err := CreateDriversCollection(db, "drivers"); err != nil {
		t.Fatalf("failed to update the collection: %v", err)
	}
	if _, err := coll.UpdateOne(ctx, bson.M{}, credit); err != nil {
		t.Fatalf("the updated validator rejected a legacy document: %v", err)
	}
}

func TestCollectionsCanBeCreatedAgain(t *testing.T) {
	db := mongotest.Database(t)

	// Every replica runs these at startup
	for name, create := range map[string]func(*mongo.Database, string) (*mongo.Collection, error){
		"regions":      CreateRegionsCollection,
		"pricing":      CreatePricingCollection,
		"ride_fares":   CreateRideFaresCollection,
		"trips":        CreateTripsCollection,
		"riders":       CreateRidersCollection,
		"drivers":      CreateDriversCollection,
		"transactions": CreateTransactionsCollection,
	} {
		for range 2 {
			if _, err := create(db, name); err != nil {
				t.Errorf("failed to create %s: %v", name, err)
			}
		}
	}
}

func TestDriversValidatorRejectsInvalidValues(t *testing.T) {
	ctx := context.Background()
	coll, err := CreateDriversCollection(mongotest.Database(t), "drivers")
	if err != nil {
		t.Fatalf("failed to create collection: %v", err)
	}
	mongotest.Insert(t, coll, legacyDriver("driver@example.com"))

	for field, value := range map[string]any{
		"available_balance": 10.5,
		"current_rating":    5.1,
		"tier":              "platinum",
		"status":            "driving",
		"credited_trips":    bson.A{"not an object ID"},
	} {
		t.Run(field, func(t *testing.T) {
			_, err := coll.UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{field: value}})
			requireRejected(t, err)
		})
	}
}

func TestUniqueEmailIndexReplacesLegacyIndex(t *testing.T) {
	ctx, db := context.Background(), mongotest.Database(t)
	coll := db.Collection("drivers")

	if _, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "email", Value: 1}}}); err != nil {
		t.Fatalf("failed to create legacy index: %v", err)
	}
	mongotest.Insert(t, coll, legacyDriver("driver@example.com"))

	if _, err := CreateDriversCollection(db, "drivers"); err != nil {
		t.Fatalf("failed to update the collection: %v", err)
	}
	if _, err := coll.InsertOne(ctx, legacyDriver("driver@example.com")); !IsDuplicateEmail(err) {
		t.Fatalf("expected a duplicate email error, got %v", err)
	}
}

func TestUniqueEmailIndexRefusesExistingDuplicates(t *testing.T) {
	ctx, db := context.Background(), mongotest.Database(t)
	coll := db.Collection("drivers")

	if _, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "email", Value: 1}}}); err != nil {
		t.Fatalf("failed to create legacy index: %v", err)
	}
	mongotest.Insert(t, coll, legacyDriver("same@example.com"), legacyDriver("same@example.com"))

	if _, err := CreateDriversCollection(db, "drivers"); !errors.Is(err, ErrDuplicateEmails) {
		t.Fatalf("expected ErrDuplicateEmails, got %v", err)
	}

	specs, err := coll.Indexes().ListSpecifications(ctx)
	if err != nil {
		t.Fatalf("failed to list indexes: %v", err)
	}
	for _, spec := range specs {
		if spec.Name == "email_1" {
			return
		}
	}
	t.Fatal("the legacy index was dropped although it couldn't be replaced")
}

func TestRideFaresExpireAtTheirOwnTime(t *testing.T) {
	coll, err := CreateRideFaresCollection(mongotest.Database(t), "ride_fares")
	if err != nil {
		t.Fatalf("failed to create collection: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	specs, err := coll.Indexes().ListSpecifications(ctx)
	if err != nil {
		t.Fatalf("failed to list indexes: %v", err)
	}
	for _, spec := range specs {
		if spec.Name == "expires_at_1" && spec.ExpireAfterSeconds != nil && *spec.ExpireAfterSeconds == 0 {
			return
		}
	}
	t.Fatal("ride fares have no expiry index")
}
