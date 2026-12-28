package models

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/xerdin442/wayfare/shared/types"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Numeric validators accept both BSON integer widths. Go `int` and untyped
// constants encode as int32 when they fit and int64 encodes as long, so a
// validator pinned to one width rejects writes (and, under strict validation,
// any later update to a document already holding the other width).
var (
	// integerSchema is for kobo amounts and counters
	integerSchema = bson.M{"bsonType": bson.A{"int", "long"}}

	// ratingSchema is for averaged ratings, which aggregations may write as any numeric type
	ratingSchema = bson.M{"bsonType": bson.A{"double", "int", "long"}, "minimum": 0, "maximum": 5}
)

var routeSchema = bson.M{
	"bsonType": "object",
	"required": []string{"pickup", "destination", "addresses", "distance", "duration"},
	"properties": bson.M{
		"pickup": bson.M{
			"bsonType": "object",
			"required": []string{"type", "coordinates"},
			"properties": bson.M{
				"type": bson.M{"enum": []string{"Point"}},
				"coordinates": bson.M{
					"bsonType": "array",
					"minItems": 2,
					"maxItems": 2,
					"items":    bson.M{"bsonType": "double"},
				},
			},
		},
		"destination": bson.M{
			"bsonType": "object",
			"required": []string{"type", "coordinates"},
			"properties": bson.M{
				"type": bson.M{"enum": []string{"Point"}},
				"coordinates": bson.M{
					"bsonType": "array",
					"minItems": 2,
					"maxItems": 2,
					"items":    bson.M{"bsonType": "double"},
				},
			},
		},
		"addresses": bson.M{
			"bsonType": "array",
			"minItems": 2,
			"maxItems": 2,
			"items":    bson.M{"bsonType": "string"},
		},
		"distance": bson.M{"bsonType": "double", "minimum": 0},
		"duration": bson.M{"bsonType": "double", "minimum": 0},
		"polyline": bson.M{"bsonType": "string"},
	},
}

var carPackageSchema = bson.M{
	"enum":        []string{"luxury", "sedan", "suv", "default"},
	"description": "must be a valid car package",
}

func collectionExists(ctx context.Context, db *mongo.Database, name string) (bool, error) {
	names, err := db.ListCollectionNames(ctx, bson.M{"name": name})
	if err != nil {
		return false, err
	}
	return len(names) > 0, nil
}

// ensureCollection creates the collection with its validator, or applies the
// validator to an existing collection, then creates its indexes. Only the
// service that owns a collection should call this.
func ensureCollection(ctx context.Context, db *mongo.Database, name string, jsonSchema bson.M, indexes []mongo.IndexModel) (*mongo.Collection, error) {
	validator := bson.M{"$jsonSchema": jsonSchema}

	exists, err := collectionExists(ctx, db, name)
	if err != nil {
		return nil, err
	}

	if !exists {
		opts := options.CreateCollection().SetValidator(validator)
		if err := db.CreateCollection(ctx, name, opts); err != nil {
			return nil, err
		}
	} else {
		cmd := bson.D{
			{Key: "collMod", Value: name},
			{Key: "validator", Value: validator},
		}
		if err := db.RunCommand(ctx, cmd).Err(); err != nil {
			return nil, err
		}
	}

	collection := db.Collection(name)

	if len(indexes) > 0 {
		if _, err := collection.Indexes().CreateMany(ctx, indexes); err != nil {
			return nil, err
		}
	}

	return collection, nil
}

// uniqueEmailIndexName names the unique email index. Earlier versions created a
// non-unique "email_1" index on the same key, which ensureUniqueEmailIndex replaces.
const uniqueEmailIndexName = "unique_email"

// ErrDuplicateEmails is returned at startup when existing accounts share an email,
// which prevents the unique index from being built.
var ErrDuplicateEmails = errors.New("collection has accounts that share an email")

// ensureUniqueEmailIndex makes email unique. A legacy non-unique index on the same
// key is dropped first, because MongoDB won't hold two indexes with the same key
// pattern. If accounts already share an email nothing is changed and
// ErrDuplicateEmails is returned, so the duplicates can be resolved by hand.
func ensureUniqueEmailIndex(ctx context.Context, coll *mongo.Collection) error {
	cursor, err := coll.Indexes().List(ctx)
	if err != nil {
		return err
	}

	var existing []struct {
		Name   string `bson:"name"`
		Key    bson.D `bson:"key"`
		Unique bool   `bson:"unique"`
	}
	if err := cursor.All(ctx, &existing); err != nil {
		return err
	}

	var legacy []string
	for _, idx := range existing {
		if len(idx.Key) != 1 || idx.Key[0].Key != "email" {
			continue
		}
		if idx.Unique {
			return nil // already migrated
		}
		legacy = append(legacy, idx.Name)
	}

	duplicates, err := coll.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$group", Value: bson.M{"_id": "$email", "count": bson.M{"$sum": 1}}}},
		{{Key: "$match", Value: bson.M{"count": bson.M{"$gt": 1}}}},
		{{Key: "$limit", Value: 1}},
	})
	if err != nil {
		return err
	}
	hasDuplicates := duplicates.Next(ctx)
	if err := duplicates.Close(ctx); err != nil {
		return err
	}
	if hasDuplicates {
		return fmt.Errorf("%w: %s", ErrDuplicateEmails, coll.Name())
	}

	for _, name := range legacy {
		// Another replica starting at the same time may have dropped it already
		if err := coll.Indexes().DropOne(ctx, name); err != nil && !isIndexNotFound(err) {
			return err
		}
	}

	_, err = coll.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "email", Value: 1}},
		Options: options.Index().SetName(uniqueEmailIndexName).SetUnique(true),
	})
	return err
}

func isIndexNotFound(err error) bool {
	var cmdErr mongo.CommandError
	return errors.As(err, &cmdErr) && cmdErr.Code == 27 // IndexNotFound
}

func CreateRegionsCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{"name", "boundary"},
		"properties": bson.M{
			"name": bson.M{"bsonType": "string"},
			"boundary": bson.M{
				"bsonType": "object",
				"required": []string{"type", "coordinates"},
				"properties": bson.M{
					"type": bson.M{
						"enum": []string{"Polygon"},
					},
					"coordinates": bson.M{
						"bsonType": "array",
						"items": bson.M{
							"bsonType": "array",
							"items": bson.M{
								"bsonType": "array",
								"minItems": 2,
								"maxItems": 2,
								"items":    bson.M{"bsonType": "double"},
							},
						},
					},
				},
			},
		},
	}

	// 2dsphere index on boundary field for geospatial queries
	return ensureCollection(context.Background(), db, name, jsonSchema, []mongo.IndexModel{
		{Keys: bson.D{{Key: "boundary", Value: "2dsphere"}}},
	})
}

func CreatePricingCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{
			"region_id", "car_package", "base_fee",
			"per_km", "per_minute", "min_fare", "after_hours_fee",
		},
		"properties": bson.M{
			"region_id":       bson.M{"bsonType": "objectId"},
			"car_package":     carPackageSchema,
			"base_fee":        integerSchema,
			"per_km":          integerSchema,
			"per_minute":      integerSchema,
			"after_hours_fee": integerSchema,
			"min_fare":        integerSchema,
		},
	}

	return ensureCollection(context.Background(), db, name, jsonSchema, []mongo.IndexModel{
		{Keys: bson.D{{Key: "region_id", Value: 1}}},
	})
}

func CreateRideFaresCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{"user_id", "region_id", "car_package", "amount", "expires_at", "route"},
		"properties": bson.M{
			"user_id":     bson.M{"bsonType": "objectId"},
			"region_id":   bson.M{"bsonType": "objectId"},
			"car_package": carPackageSchema,
			"amount":      integerSchema,
			"expires_at":  bson.M{"bsonType": "date"},
			"route":       routeSchema,
		},
	}

	// Expired fares are removed by a TTL index
	return ensureCollection(context.Background(), db, name, jsonSchema, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "expires_at", Value: 1}},
			Options: options.Index().SetExpireAfterSeconds(0),
		},
	})
}

func CreateTripsCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{"user_id", "region", "route", "status", "ride_fare", "car_package"},
		"properties": bson.M{
			"user_id":   bson.M{"bsonType": "objectId"},
			"driver_id": bson.M{"bsonType": "objectId"},
			"region":    bson.M{"bsonType": "string"},
			"route":     routeSchema,
			"status": bson.M{
				"enum":        []string{"searching", "aborted", "matched", "active", "awaiting_payment", "completed", "cancelled"},
				"description": "must be a valid trip status value",
			},
			"ride_fare":     integerSchema,
			"car_package":   carPackageSchema,
			"started_at":    bson.M{"bsonType": "date"},
			"ended_at":      bson.M{"bsonType": "date"},
			"rating":        bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1, "maximum": 5},
			"rider_comment": bson.M{"bsonType": "string"},
			"driver_tip":    integerSchema,
			"driver_credit": bson.M{
				"bsonType": "object",
				"required": []string{"cash_payment", "tip", "transaction_fee"},
				"properties": bson.M{
					"cash_payment":    bson.M{"bsonType": "bool"},
					"tip":             integerSchema,
					"transaction_fee": integerSchema,
				},
			},
		},
	}

	indexes := []mongo.IndexModel{
		// 2dsphere indexes for spatial queries on trip routes
		{Keys: bson.D{{Key: "route.pickup", Value: "2dsphere"}}},
		{Keys: bson.D{{Key: "route.destination", Value: "2dsphere"}}},

		// Search indexes
		{Keys: bson.D{{Key: "user_id", Value: 1}}},
		{Keys: bson.D{{Key: "driver_id", Value: 1}}},

		// A rider can only have one trip in a live state at a time.
		// Completed, aborted and cancelled trips fall out of the partial index.
		{
			Keys: bson.D{{Key: "user_id", Value: 1}},
			Options: options.Index().
				SetName("unique_active_trip_per_user").
				SetUnique(true).
				SetPartialFilterExpression(bson.M{
					"status": bson.M{"$in": []types.TripStatus{
						types.TripStatusSearching,
						types.TripStatusMatched,
						types.TripStatusActive,
						types.TripStatusAwaitingPayment,
					}},
				}),
		},

		// Supports the nightly rating aggregation and the stale-searching sweep.
		{Keys: bson.D{
			{Key: "status", Value: 1},
			{Key: "created_at", Value: 1},
			{Key: "driver_id", Value: 1},
			{Key: "rating", Value: 1},
		}},
	}

	return ensureCollection(context.Background(), db, name, jsonSchema, indexes)
}

func CreateRidersCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	ctx := context.Background()

	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{"name", "email", "phone", "password", "profile_picture"},
		"properties": bson.M{
			"name":            bson.M{"bsonType": "string"},
			"email":           bson.M{"bsonType": "string"},
			"password":        bson.M{"bsonType": "string"},
			"phone":           bson.M{"bsonType": "string"},
			"profile_picture": bson.M{"bsonType": "string"},
		},
	}

	collection, err := ensureCollection(ctx, db, name, jsonSchema, nil)
	if err != nil {
		return nil, err
	}

	if err := ensureUniqueEmailIndex(ctx, collection); err != nil {
		return nil, err
	}

	return collection, nil
}

func CreateDriversCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	ctx := context.Background()

	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{
			"name", "email", "password", "profile_picture",
			"car_package", "car_plate", "current_rating", "is_verified",
			"total_completed_trips", "lifetime_rating_avg", "status",
			"available_balance", "pending_payout", "pending_returns",
			"outstanding_returns", "transfer_recipient_code", "tier",
			"phone", "verification_photos", "car_model", "car_color",
		},
		"properties": bson.M{
			"name":                    bson.M{"bsonType": "string"},
			"email":                   bson.M{"bsonType": "string"},
			"phone":                   bson.M{"bsonType": "string"},
			"password":                bson.M{"bsonType": "string"},
			"car_package":             carPackageSchema,
			"profile_picture":         bson.M{"bsonType": "string"},
			"verification_photos":     bson.M{"bsonType": "array", "items": bson.M{"bsonType": "string"}},
			"is_verified":             bson.M{"bsonType": "bool"},
			"car_plate":               bson.M{"bsonType": "string"},
			"car_model":               bson.M{"bsonType": "string"},
			"car_color":               bson.M{"bsonType": "string"},
			"current_rating":          ratingSchema,
			"total_completed_trips":   integerSchema,
			"lifetime_rating_avg":     ratingSchema,
			"available_balance":       integerSchema,
			"pending_payout":          integerSchema,
			"payout_seq":              integerSchema,
			"reversed_payouts":        bson.M{"bsonType": "array", "items": bson.M{"bsonType": "string"}},
			"credited_trips":          bson.M{"bsonType": "array", "items": bson.M{"bsonType": "objectId"}},
			"pending_returns":         integerSchema,
			"outstanding_returns":     integerSchema,
			"transfer_recipient_code": bson.M{"bsonType": "string"},
			"tier": bson.M{
				"enum":        []string{"gold", "silver", "bronze"},
				"description": "must be one of the supported driver tiers",
			},
			"status": bson.M{
				"enum":        []string{"online", "offline", "busy"},
				"description": "must be a valid driver status value",
			},
		},
	}

	collection, err := ensureCollection(ctx, db, name, jsonSchema, []mongo.IndexModel{
		{Keys: bson.D{{Key: "transfer_recipient_code", Value: 1}}},
	})
	if err != nil {
		return nil, err
	}

	if err := ensureUniqueEmailIndex(ctx, collection); err != nil {
		return nil, err
	}

	return collection, nil
}

func CreateTransactionsCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{"amount", "status", "type"},
		"properties": bson.M{
			"trip_id":               bson.M{"bsonType": "objectId"},
			"driver_id":             bson.M{"bsonType": "objectId"},
			"driver_recipient_code": bson.M{"bsonType": "string"},
			"user_id":               bson.M{"bsonType": "objectId"},
			"trip_rating":           bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1, "maximum": 5},
			"rider_comment":         bson.M{"bsonType": "string"},
			"type": bson.M{
				"enum":        []string{"ride_fare", "payout", "returns"},
				"description": "must be a valid transaction type",
			},
			"provider": bson.M{
				"enum":        []string{"paystack", "flutterwave"},
				"description": "must be one of the supported payment providers",
			},
			"amount":          integerSchema,
			"expected_amount": integerSchema,
			"checkout_url":    bson.M{"bsonType": "string"},
			"status": bson.M{
				"enum":        []string{"pending", "success", "failed", "reversed", "aborted"},
				"description": "must be a valid payment status value",
			},
			"transfer_fee": integerSchema,
			"payout_seq":   integerSchema,
			"reversed_at":  bson.M{"bsonType": "date"},
		},
	}

	indexes := []mongo.IndexModel{
		// Search indexes
		{Keys: bson.D{{Key: "trip_id", Value: 1}}},
		{Keys: bson.D{{Key: "driver_id", Value: 1}}},
		{Keys: bson.D{{Key: "driver_recipient_code", Value: 1}}},

		// Support the newest-pending-transaction lookup used to reuse checkout
		// sessions, and the paid-trip check, for both trips and driver returns.
		{Keys: bson.D{
			{Key: "trip_id", Value: 1},
			{Key: "status", Value: 1},
			{Key: "created_at", Value: -1},
		}},
		{Keys: bson.D{
			{Key: "driver_id", Value: 1},
			{Key: "status", Value: 1},
			{Key: "created_at", Value: -1},
		}},

		// Each numbered payout can be in flight or paid only once. Failed and reversed
		// payouts fall out of the partial index, so the next run can retry them.
		{
			Keys: bson.D{{Key: "driver_id", Value: 1}, {Key: "payout_seq", Value: 1}},
			Options: options.Index().
				SetName("unique_live_payout_per_driver").
				SetUnique(true).
				SetPartialFilterExpression(bson.M{
					"payout_seq": bson.M{"$exists": true},
					"status": bson.M{"$in": []types.PaymentStatus{
						types.PaymentStatusPending,
						types.PaymentStatusSuccess,
					}},
				}),
		},
	}

	return ensureCollection(context.Background(), db, name, jsonSchema, indexes)
}

// IsDuplicateEmail reports whether err is a write rejected by the unique email
// index, as opposed to a duplicate on another unique key.
func IsDuplicateEmail(err error) bool {
	return mongo.IsDuplicateKeyError(err) && strings.Contains(err.Error(), uniqueEmailIndexName)
}
