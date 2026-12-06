package models

import (
	"context"

	"github.com/xerdin442/wayfare/shared/types"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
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

func CreateRegionsCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	ctx := context.Background()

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

	// Create 2dsphere index on boundary field for geospatial queries
	spatialIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "boundary", Value: "2dsphere"}},
	}

	if _, err := collection.Indexes().CreateOne(ctx, spatialIndex); err != nil {
		return nil, err
	}

	return collection, nil
}

func CreatePricingColelction(db *mongo.Database, name string) (*mongo.Collection, error) {
	ctx := context.Background()

	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{
			"region_id", "car_package", "base_fee",
			"per_km", "per_minute", "min_fare", "after_hours_fee",
		},
		"properties": bson.M{
			"region_id":       bson.M{"bsonType": "objectId"},
			"car_package":     carPackageSchema,
			"base_fee":        bson.M{"bsonType": "long"},
			"per_km":          bson.M{"bsonType": "long"},
			"per_minute":      bson.M{"bsonType": "long"},
			"after_hours_fee": bson.M{"bsonType": "long"},
			"min_fare":        bson.M{"bsonType": "long"},
		},
	}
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

	// Create region index for faster qeuries
	regionIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "region_id", Value: 1}},
	}

	if _, err := collection.Indexes().CreateOne(ctx, regionIndex); err != nil {
		return nil, err
	}

	return collection, nil
}

func CreateRideFaresColelction(db *mongo.Database, name string) (*mongo.Collection, error) {
	ctx := context.Background()

	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{"user_id", "region_id", "car_package", "amount", "expires_at", "route"},
		"properties": bson.M{
			"user_id":     bson.M{"bsonType": "objectId"},
			"region_id":   bson.M{"bsonType": "objectId"},
			"car_package": carPackageSchema,
			"amount":      bson.M{"bsonType": "long"},
			"expires_at":  bson.M{"bsonType": "date"},
			"route":       routeSchema,
		},
	}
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

	// Create expiration index
	fareExpirationIndex := mongo.IndexModel{
		Keys:    bson.D{{Key: "expires_at", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(0),
	}
	if _, err := collection.Indexes().CreateOne(ctx, fareExpirationIndex); err != nil {
		return nil, err
	}

	return collection, nil
}

func CreateTripsColelction(db *mongo.Database, name string) (*mongo.Collection, error) {
	ctx := context.Background()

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
			"ride_fare":     bson.M{"bsonType": "long"},
			"car_package":   carPackageSchema,
			"started_at":    bson.M{"bsonType": "date"},
			"ended_at":      bson.M{"bsonType": "date"},
			"rating":        bson.M{"bsonType": "int", "minimum": 1, "maximum": 5},
			"rider_comment": bson.M{"bsonType": "string"},
			"driver_tip":    bson.M{"bsonType": "long"},
		},
	}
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

	// Create 2dsphere indexes for spatial queries on trip routes
	pickupIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "route.pickup", Value: "2dsphere"}},
	}
	destinationIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "route.destination", Value: "2dsphere"}},
	}

	// Create search indexes
	userIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}},
	}
	driverIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "driver_id", Value: 1}},
	}

	// A rider can only have one trip in a live state at a time.
	// Completed, aborted and cancelled trips fall out of the partial index.
	activeTripIndex := mongo.IndexModel{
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
	}

	// Supports the nightly rating aggregation and the stale-searching sweep.
	statusIndex := mongo.IndexModel{
		Keys: bson.D{
			{Key: "status", Value: 1},
			{Key: "created_at", Value: 1},
			{Key: "driver_id", Value: 1},
			{Key: "rating", Value: 1},
		},
	}

	if _, err := collection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		pickupIndex, destinationIndex, userIndex, driverIndex, activeTripIndex, statusIndex,
	}); err != nil {
		return nil, err
	}

	return collection, nil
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

	emailIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "email", Value: 1}},
	}

	if _, err := collection.Indexes().CreateOne(ctx, emailIndex); err != nil {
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
			"current_rating":          bson.M{"bsonType": "double", "minimum": 0, "maximum": 5},
			"total_completed_trips":   bson.M{"bsonType": "int"},
			"lifetime_rating_avg":     bson.M{"bsonType": "double", "minimum": 0, "maximum": 5},
			"available_balance":       bson.M{"bsonType": "long"},
			"pending_payout":          bson.M{"bsonType": "long"},
			"pending_returns":         bson.M{"bsonType": "long"},
			"outstanding_returns":     bson.M{"bsonType": "long"},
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

	// Create search indexes
	emailIndex := mongo.IndexModel{
		Keys: bson.D{{Key: "email", Value: 1}},
	}
	recipientCodeIndex := mongo.IndexModel{
		Keys: bson.D{
			{Key: "transfer_recipient_code", Value: 1},
		},
	}

	if _, err := collection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		emailIndex, recipientCodeIndex,
	}); err != nil {
		return nil, err
	}

	return collection, nil
}

func CreateTransactionsCollection(db *mongo.Database, name string) (*mongo.Collection, error) {
	ctx := context.Background()

	jsonSchema := bson.M{
		"bsonType": "object",
		"required": []string{"amount", "status", "type"},
		"properties": bson.M{
			"trip_id":               bson.M{"bsonType": "objectId"},
			"driver_id":             bson.M{"bsonType": "objectId"},
			"driver_recipient_code": bson.M{"bsonType": "string"},
			"type": bson.M{
				"enum":        []string{"ride_fare", "payout", "returns"},
				"description": "must be a valid transaction type",
			},
			"provider": bson.M{
				"enum":        []string{"paystack", "flutterwave"},
				"description": "must be one of the supported payment providers",
			},
			"amount": bson.M{"bsonType": "long"},
			"status": bson.M{
				"enum":        []string{"pending", "success", "failed", "reversed", "aborted"},
				"description": "must be a valid payment status value",
			},
			"transfer_fee": bson.M{"bsonType": "long"},
		},
	}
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

	// Create search indexes
	tripIndex := mongo.IndexModel{
		Keys: bson.D{
			{Key: "trip_id", Value: 1},
		},
	}
	driverIndex := mongo.IndexModel{
		Keys: bson.D{
			{Key: "driver_id", Value: 1},
		},
	}
	recipientCodeIndex := mongo.IndexModel{
		Keys: bson.D{
			{Key: "driver_recipient_code", Value: 1},
		},
	}

	if _, err := collection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		tripIndex, driverIndex, recipientCodeIndex,
	}); err != nil {
		return nil, err
	}

	return collection, nil
}
