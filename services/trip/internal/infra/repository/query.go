package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/paulmach/orb"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/shared/metrics"
	"github.com/xerdin442/wayfare/shared/models"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var statusChangesTotal = metrics.NewCounter("trips.status_changes", "Trips that entered a status")

func recordStatusChange(ctx context.Context, status types.TripStatus) {
	statusChangesTotal.Add(ctx, 1, metric.WithAttributes(attribute.String("status", string(status))))
}

var ongoingTripStatuses = []types.TripStatus{
	types.TripStatusMatched,
	types.TripStatusActive,
	types.TripStatusAwaitingPayment,
}

var activeTripStatuses = append([]types.TripStatus{types.TripStatusSearching}, ongoingTripStatuses...)

type TripRepository struct {
	regionColl   *mongo.Collection
	pricingColl  *mongo.Collection
	rideFareColl *mongo.Collection
	tripColl     *mongo.Collection
}

type TripUpdateData struct {
	DriverID  string
	NewStatus types.TripStatus
	// AllowedFrom limits the update to trips currently in one of these statuses.
	// An empty list skips the status guard.
	AllowedFrom  []types.TripStatus
	StartedAt    time.Time
	EndedAt      time.Time
	Rating       int32
	RiderComment string
	DriverTip    int64
	DriverCredit *models.DriverCredit
}

func NewTripRepository(db *mongo.Database) *TripRepository {
	regionCollection, err := models.CreateRegionsCollection(db, "regions")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create regions collection")
	}

	pricingCollection, err := models.CreatePricingCollection(db, "pricing")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create pricing collection")
	}

	rideFareCollection, err := models.CreateRideFaresCollection(db, "ride_fares")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create ride_fares collection")
	}

	tripCollection, err := models.CreateTripsCollection(db, "trips")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create trips collection")
	}

	return &TripRepository{
		regionColl:   regionCollection,
		pricingColl:  pricingCollection,
		rideFareColl: rideFareCollection,
		tripColl:     tripCollection,
	}
}

func (r *TripRepository) StoreRideFares(ctx context.Context, rideFares []*pb.RideFare, route models.RouteDetails, userId, regionId string) error {
	userIdHex, err := bson.ObjectIDFromHex(userId)
	if err != nil {
		log.Error().Err(err).Str("id", userId).Msg("Invalid user ID")
		return err
	}

	regionIdHex, err := bson.ObjectIDFromHex(regionId)
	if err != nil {
		log.Error().Err(err).Str("id", regionId).Msg("Invalid region ID")
		return err
	}

	docs := make([]*models.RideFareModel, 0, len(rideFares))

	for _, fare := range rideFares {
		id := bson.NewObjectID()
		fare.Id = id.Hex() // Mutate the pb.RideFare pointer

		docs = append(docs, &models.RideFareModel{
			ID:         id,
			UserID:     userIdHex,
			RegionID:   regionIdHex,
			CarPackage: types.CarPackage(fare.PackageSlug),
			Amount:     fare.Amount,
			ExpiresAt:  time.Now().Add(15 * time.Minute), // Documents are dropped after 15mins
			Route:      route,
			CreatedAt:  time.Now(),
			UpdatedAt:  time.Now(),
		})
	}

	if _, err := r.rideFareColl.InsertMany(ctx, docs); err != nil {
		log.Error().Err(err).Str("collection", "ride_fares").Msg("Database insert error")
		return err
	}

	return nil
}

func (r *TripRepository) GetRegionBounds(ctx context.Context, pickupCoords orb.Point) (*models.RegionModel, error) {
	filter := bson.M{
		"boundary": bson.M{
			"$geoIntersects": bson.M{
				"$geometry": bson.M{
					"type":        "Point",
					"coordinates": pickupCoords,
				},
			},
		},
	}

	var region *models.RegionModel
	err := r.regionColl.FindOne(ctx, filter).Decode(&region)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, util.ErrUnsupportedLocation
		}
		log.Error().Err(err).Str("collection", "regions").Msg("Database query error")
		return nil, err
	}

	return region, nil
}

func (r *TripRepository) GetPricingPerRegion(ctx context.Context, regionId string) ([]*models.PricingModel, error) {
	regionIdHex, err := bson.ObjectIDFromHex(regionId)
	if err != nil {
		log.Error().Err(err).Str("id", regionId).Msg("Invalid region ID")
		return nil, err
	}

	cursor, err := r.pricingColl.Find(ctx, bson.M{"region_id": regionIdHex})
	if err != nil {
		log.Error().Err(err).Str("collection", "pricing").Msg("Database query error")
		return nil, err
	}
	defer cursor.Close(ctx)

	var pricingCategories []*models.PricingModel
	if err := cursor.All(ctx, &pricingCategories); err != nil {
		log.Error().Err(err).Str("collection", "pricing").Msg("Database cursor error")
		return nil, err
	}

	return pricingCategories, nil
}

func (r *TripRepository) GetTripByID(ctx context.Context, tripId string) (*models.TripModel, error) {
	tripIdHex, err := bson.ObjectIDFromHex(tripId)
	if err != nil {
		log.Error().Err(err).Str("id", tripId).Msg("Invalid trip ID")
		return nil, util.ErrDocumentNotFound
	}

	var trip models.TripModel
	err = r.tripColl.FindOne(ctx, bson.M{"_id": tripIdHex}).Decode(&trip)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, util.ErrDocumentNotFound
		}
		log.Error().Err(err).Str("collection", "trips").Msg("Database query error")
		return nil, err
	}

	return &trip, nil
}

func (r *TripRepository) CreateTrip(ctx context.Context, fareId, userId string) (*models.TripModel, error) {
	userIdHex, err := bson.ObjectIDFromHex(userId)
	if err != nil {
		log.Error().Err(err).Str("id", userId).Msg("Invalid user ID")
		return nil, err
	}

	fareIdHex, err := bson.ObjectIDFromHex(fareId)
	if err != nil {
		log.Error().Err(err).Str("id", fareId).Msg("Invalid ride fare ID")
		return nil, err
	}

	// Reject a second live trip before consuming the fare.
	activeTrips, err := r.tripColl.CountDocuments(ctx, bson.M{
		"user_id": userIdHex,
		"status":  bson.M{"$in": activeTripStatuses},
	}, options.Count().SetLimit(1))
	if err != nil {
		log.Error().Err(err).Str("collection", "trips").Msg("Database count error")
		return nil, err
	}
	if activeTrips > 0 {
		return nil, util.ErrTripInProgress
	}

	// Consume the fare atomically, so one preview can't start more than one trip.
	var rideFare models.RideFareModel
	err = r.rideFareColl.FindOneAndDelete(ctx, bson.M{
		"_id":        fareIdHex,
		"user_id":    userIdHex,
		"expires_at": bson.M{"$gt": time.Now()},
	}).Decode(&rideFare)

	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, util.ErrTripSessionExpired
		}
		log.Error().Err(err).Str("collection", "ride_fares").Msg("Database query error")
		return nil, err
	}

	var region models.RegionModel
	err = r.regionColl.FindOne(ctx, bson.M{
		"_id": rideFare.RegionID,
	}).Decode(&region)

	if err != nil {
		log.Error().Err(err).Str("collection", "regions").Msg("Database query error")
		return nil, err
	}

	trip := &models.TripModel{
		ID:         bson.NewObjectID(),
		UserID:     userIdHex,
		Region:     region.Name,
		Status:     types.TripStatusSearching,
		RideFare:   rideFare.Amount,
		CarPackage: rideFare.CarPackage,
		Route:      rideFare.Route,
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
	}

	if _, err = r.tripColl.InsertOne(ctx, trip); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, util.ErrTripInProgress
		}
		log.Error().Err(err).Str("collection", "trips").Msg("Database insert error")
		return nil, err
	}
	recordStatusChange(ctx, trip.Status)

	return trip, nil
}

func (r *TripRepository) UpdateTrip(ctx context.Context, tripId string, data *TripUpdateData) (*models.TripModel, bool, error) {
	tripIdHex, err := bson.ObjectIDFromHex(tripId)
	if err != nil {
		log.Error().Err(err).Str("id", tripId).Msg("Invalid trip ID")
		return nil, false, err
	}

	updateData := bson.M{
		"updated_at": time.Now(),
	}

	if data.DriverID != "" {
		driverIdHex, err := bson.ObjectIDFromHex(data.DriverID)
		if err != nil {
			log.Error().Err(err).Str("id", data.DriverID).Msg("Invalid driver ID")
			return nil, false, err
		}

		updateData["driver_id"] = driverIdHex
	}

	if data.NewStatus != "" {
		updateData["status"] = data.NewStatus
	}
	if data.Rating != 0 {
		updateData["rating"] = data.Rating
	}
	if data.RiderComment != "" {
		updateData["rider_comment"] = data.RiderComment
	}
	if !data.StartedAt.IsZero() {
		updateData["started_at"] = data.StartedAt
	}
	if !data.EndedAt.IsZero() {
		updateData["ended_at"] = data.EndedAt
	}
	if data.DriverTip != 0 {
		updateData["driver_tip"] = data.DriverTip
	}
	if data.DriverCredit != nil {
		updateData["driver_credit"] = data.DriverCredit
	}

	update := bson.M{
		"$set": updateData,
	}

	filter := bson.M{"_id": tripIdHex}
	if len(data.AllowedFrom) > 0 {
		filter["status"] = bson.M{"$in": data.AllowedFrom}
	}

	res, err := r.tripColl.UpdateOne(ctx, filter, update)
	if err != nil {
		log.Error().Err(err).Str("collection", "trips").Msg("Database update error")
		return nil, false, err
	}
	if res.MatchedCount > 0 && data.NewStatus != "" {
		recordStatusChange(ctx, data.NewStatus)
	}

	trip, err := r.GetTripByID(ctx, tripId)
	if err != nil {
		return nil, false, err
	}

	if res.MatchedCount == 0 {
		// The trip is already in the target state, so this event was processed before.
		if data.NewStatus != "" && trip.Status == data.NewStatus {
			return trip, false, nil
		}
		// Another event won the race but left the trip in an allowed state.
		if slices.Contains(data.AllowedFrom, trip.Status) {
			return trip, false, nil
		}

		return trip, false, fmt.Errorf("%w: cannot move trip from %s", util.ErrInvalidTripTransition, trip.Status)
	}

	return trip, true, nil
}

// ClearDriverCredit records that the driver of a completed trip has been credited.
func (r *TripRepository) ClearDriverCredit(ctx context.Context, tripId string) error {
	tripIdHex, err := bson.ObjectIDFromHex(tripId)
	if err != nil {
		return fmt.Errorf("invalid trip ID %q: %w", tripId, err)
	}

	update := bson.M{"$unset": bson.M{"driver_credit": ""}}
	if _, err := r.tripColl.UpdateOne(ctx, bson.M{"_id": tripIdHex}, update); err != nil {
		return fmt.Errorf("failed to clear driver credit: %w", err)
	}

	return nil
}

func (r *TripRepository) UpdateDriverRatingAndTier(ctx context.Context) error {
	oneYearAgo := time.Now().AddDate(-1, 0, 0)

	// Calculate driver rating using Bayesian Average: ((C * m) + S) / (C + N)
	// C = Confidence value
	// m = Global mean
	// S = Sum of ratings
	// N = Number of ratings

	const globalMean = 3.0
	const confidenceValue = 7.0

	pipeline := mongo.Pipeline{
		// Only completed trips count towards a rating or a tier.
		{{Key: "$match", Value: bson.M{"status": types.TripStatusCompleted}}},

		{{Key: "$group", Value: bson.M{
			"_id":         "$driver_id",
			"lifetimeAvg": bson.M{"$avg": "$rating"},
			"completedTrips": bson.M{
				"$sum": bson.M{
					"$cond": bson.A{bson.M{"$gte": bson.A{"$created_at", oneYearAgo}}, 1, 0},
				},
			},
			"numOfRatedTrips": bson.M{
				"$sum": bson.M{
					"$cond": bson.A{
						bson.M{"$and": bson.A{
							bson.M{"$gte": bson.A{"$created_at", oneYearAgo}},
							bson.M{"$gt": bson.A{"$rating", 0}},
						}},
						1, 0,
					},
				},
			},
			"sumOfRatings": bson.M{
				"$sum": bson.M{
					"$cond": bson.A{
						bson.M{"$and": bson.A{
							bson.M{"$gte": bson.A{"$created_at", oneYearAgo}},
							bson.M{"$gt": bson.A{"$rating", 0}},
						}},
						"$rating", 0,
					},
				},
			},
		}}},

		// Project final ratings using the Bayesian formula, with the prior applied
		// when a driver has completed trips but hasn't been rated yet.
		{{Key: "$project", Value: bson.M{
			"lifetime_rating_avg": bson.M{"$ifNull": bson.A{"$lifetimeAvg", 0.0}},
			"current_rating": bson.M{
				"$cond": bson.A{
					bson.M{"$eq": bson.A{"$numOfRatedTrips", 0}},
					globalMean,
					bson.M{
						"$divide": bson.A{
							bson.M{"$add": bson.A{bson.M{"$multiply": bson.A{confidenceValue, globalMean}}, "$sumOfRatings"}},
							bson.M{"$add": bson.A{confidenceValue, "$numOfRatedTrips"}},
						},
					},
				},
			},
			"tier": bson.M{
				"$cond": bson.A{
					bson.M{"$gte": bson.A{"$completedTrips", 1000}},
					types.TierGold,
					bson.M{
						"$cond": bson.A{
							bson.M{"$gte": bson.A{"$completedTrips", 300}},
							types.TierSilver,
							types.TierBronze,
						},
					},
				},
			},
			"updated_at": time.Now(),
		}}},

		// Update driver profiles with calculated ratings
		{{Key: "$merge", Value: bson.M{
			"into":           "drivers",
			"on":             "_id",
			"whenMatched":    "merge",
			"whenNotMatched": "discard",
		}}},
	}

	cursor, err := r.tripColl.Aggregate(ctx, pipeline)
	if err != nil {
		log.Error().Err(err).Str("collection", "trips").Msg("Database update error")
		return err
	}

	return cursor.Close(ctx)
}

func activeTripRequestsFilter(pickupCoords orb.Point) bson.M {
	const maxDistanceMeters = 5000.0
	const earthRadiusMeters = 6378137.0 // WGS84 mean radius for earth

	return bson.M{
		"status": bson.M{"$in": ongoingTripStatuses},
		"route.pickup": bson.M{
			"$geoWithin": bson.M{
				"$centerSphere": []any{
					[]float64{pickupCoords.Lon(), pickupCoords.Lat()},
					maxDistanceMeters / earthRadiusMeters,
				},
			},
		},
	}
}

func (r *TripRepository) GetActiveTripRequests(ctx context.Context, pickupCoords orb.Point) (int64, error) {
	count, err := r.tripColl.CountDocuments(ctx, activeTripRequestsFilter(pickupCoords))
	if err != nil {
		log.Error().Err(err).Str("collection", "trips").Msg("Database count error")
		return 0, err
	}

	return count, nil
}

func (r *TripRepository) GetStaleSearchingTrips(ctx context.Context, timeAgo time.Time) ([]*models.TripModel, error) {
	cursor, err := r.tripColl.Find(ctx, bson.M{
		"status":     types.TripStatusSearching,
		"created_at": bson.M{"$lt": timeAgo},
	}, options.Find().SetLimit(100))
	if err != nil {
		log.Error().Err(err).Str("collection", "trips").Msg("Database query error")
		return nil, err
	}
	defer cursor.Close(ctx)

	var trips []*models.TripModel
	if err := cursor.All(ctx, &trips); err != nil {
		log.Error().Err(err).Msg("Failed to decode stale trips")
		return nil, err
	}

	return trips, nil
}

func (r *TripRepository) GetLastUnratedTrip(ctx context.Context, userId string) (*models.TripModel, error) {
	userIdHex, err := bson.ObjectIDFromHex(userId)
	if err != nil {
		log.Error().Err(err).Str("id", userId).Msg("Invalid user ID")
		return nil, err
	}

	filter := bson.M{
		"user_id": userIdHex,
		"status":  types.TripStatusCompleted,
	}

	var trip models.TripModel
	err = r.tripColl.FindOne(ctx, filter, options.FindOne().SetSort(bson.M{"created_at": -1})).Decode(&trip)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		log.Error().Err(err).Str("user_id", userId).Msg("Failed to find last trip")
		return nil, err
	}

	if trip.Rating > 0 {
		return nil, nil
	}

	return &trip, nil
}

func (r *TripRepository) GetUserTripHistory(ctx context.Context, userId string) ([]*models.TripModel, error) {
	userIdHex, err := bson.ObjectIDFromHex(userId)
	if err != nil {
		log.Error().Err(err).Str("id", userId).Msg("Invalid user ID")
		return nil, err
	}

	filter := bson.M{
		"$or": []bson.M{
			{"user_id": userIdHex},
			{"driver_id": userIdHex},
		},
		"status": types.TripStatusCompleted,
	}

	cursor, err := r.tripColl.Find(ctx, filter, options.Find().SetSort(bson.M{"created_at": -1}))
	if err != nil {
		log.Error().Err(err).Str("user_id", userId).Msg("Failed to fetch trip history")
		return nil, err
	}
	defer cursor.Close(ctx)

	var trips []*models.TripModel
	if err := cursor.All(ctx, &trips); err != nil {
		log.Error().Err(err).Msg("Failed to decode trip history")
		return nil, err
	}

	return trips, nil
}
