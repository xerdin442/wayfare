package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/shared/models"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/crypto/bcrypt"
)

type DriverRepository struct {
	driverColl *mongo.Collection
}

// maxCreditedTrips is how many credited trips are kept per driver. Repeats arrive within
// minutes, or days when a dead-lettered message is replayed, so older trips can be dropped.
const maxCreditedTrips = 200

type DriverUpdateData struct {
	TripID                  string // set when the update credits a trip
	Status                  types.DriverStatus
	TripCountUpdate         bool
	BalanceDelta            int64
	ReturnsDelta            int64
	OutstandingReturnsReset bool
}

// PayoutConfirmation describes a payout that reached the driver's bank.
type PayoutConfirmation struct {
	DriverID      string
	RecipientCode string // identifies the driver when a payout has no driver ID
	Amount        int64  // amount taken from pending_payout, including the transfer fee
	PayoutSeq     *int64 // nil for payouts created before they were numbered
}

func NewDriverRepository(db *mongo.Database) *DriverRepository {
	driverCollection, err := models.CreateDriversCollection(db, "drivers")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create drivers collection")
	}

	return &DriverRepository{
		driverColl: driverCollection,
	}
}

func (r *DriverRepository) GetDriverByID(ctx context.Context, driverId string) (*models.DriverModel, error) {
	driverIdHex, err := bson.ObjectIDFromHex(driverId)
	if err != nil {
		log.Error().Err(err).Str("id", driverId).Msg("Invalid driver ID")
		return nil, err
	}

	var driver models.DriverModel
	err = r.driverColl.FindOne(ctx, bson.M{"_id": driverIdHex}).Decode(&driver)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, util.ErrDocumentNotFound
		}
		log.Error().Err(err).Str("collection", "drivers").Msg("Database query error")
		return nil, err
	}

	return &driver, nil
}

func (r *DriverRepository) GetEligibleDriverIDs(ctx context.Context, driverIDs []string, packageSlug types.CarPackage) ([]string, error) {
	if len(driverIDs) == 0 {
		return nil, nil
	}

	objectIDs := make([]bson.ObjectID, 0, len(driverIDs))
	for _, id := range driverIDs {
		objectID, err := bson.ObjectIDFromHex(id)
		if err != nil {
			continue
		}
		objectIDs = append(objectIDs, objectID)
	}

	if len(objectIDs) == 0 {
		return nil, nil
	}

	filter := bson.M{
		"_id":                 bson.M{"$in": objectIDs},
		"car_package":         packageSlug,
		"status":              types.DriverStatusOnline,
		"is_verified":         true,
		"outstanding_returns": int64(0),
	}

	cursor, err := r.driverColl.Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database query error")
		return nil, err
	}
	defer cursor.Close(ctx)

	var docs []struct {
		ID bson.ObjectID `bson:"_id"`
	}
	if err := cursor.All(ctx, &docs); err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database cursor error")
		return nil, err
	}

	eligible := make(map[string]struct{}, len(docs))
	for _, doc := range docs {
		eligible[doc.ID.Hex()] = struct{}{}
	}

	// Preserve proximity order from the geo search.
	ordered := make([]string, 0, len(eligible))
	for _, id := range driverIDs {
		if _, ok := eligible[id]; ok {
			ordered = append(ordered, id)
		}
	}

	return ordered, nil
}

func (r *DriverRepository) GetDriverByEmail(ctx context.Context, email string) (*models.DriverModel, error) {
	var driver models.DriverModel
	err := r.driverColl.FindOne(ctx, bson.M{"email": email}).Decode(&driver)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		log.Error().Err(err).Str("collection", "drivers").Msg("Database query error")
		return nil, err
	}

	return &driver, nil
}

func (r *DriverRepository) CreateDriverAccount(ctx context.Context, details *pb.SignupDriverRequest) (*models.DriverModel, error) {
	// Generate password hash
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(details.Password), bcrypt.DefaultCost)
	if err != nil {
		log.Error().Err(err).Msg("Failed to hash password")
		return nil, err
	}

	driverID := bson.NewObjectID()
	if details.DriverId != "" {
		driverID, err = bson.ObjectIDFromHex(details.DriverId)
		if err != nil {
			log.Error().Err(err).Str("id", details.DriverId).Msg("Invalid driver ID")
			return nil, err
		}
	}

	driver := &models.DriverModel{
		ID:                    driverID,
		Name:                  details.Name,
		Email:                 details.Email,
		Phone:                 details.Phone,
		Password:              string(hashedPassword),
		ProfilePicture:        details.ProfileImage,
		VerificationPhotos:    details.VerificationPhotos,
		IsVerified:            false,
		CarPackage:            types.PackageDefault,
		CarModel:              details.CarModel,
		CarColor:              details.CarColor,
		CarPlate:              details.CarPlate,
		CurrentRating:         0.0,
		TotalCompletedTrips:   0,
		LifetimeRatingAvg:     0.0,
		AvailableBalance:      0,
		PendingPayout:         0,
		PendingReturns:        0,
		OutstandingReturns:    0,
		TransferRecipientCode: details.TransferRecipientCode,
		Tier:                  types.TierBronze,
		Status:                types.DriverStatusOffline,
		CreatedAt:             time.Now(),
		UpdatedAt:             time.Now(),
	}

	if _, err := r.driverColl.InsertOne(ctx, driver); err != nil {
		// A concurrent signup with the same email lost the race to the unique index
		if models.IsDuplicateEmail(err) {
			return nil, util.ErrEmailTaken
		}
		log.Error().Err(err).Str("collection", "drivers").Msg("Database insert error")
		return nil, err
	}

	return driver, nil
}

// driverDetailsUpdate builds a driver update. When it credits a trip, the trip is recorded
// in the same write, which makes a repeated credit a no-op.
func driverDetailsUpdate(driverId string, data *DriverUpdateData, now time.Time) (filter, update bson.M, err error) {
	driverIdHex, err := bson.ObjectIDFromHex(driverId)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid driver ID %q: %w", driverId, err)
	}
	filter = bson.M{"_id": driverIdHex}

	setFields := bson.M{"updated_at": now}
	incFields := bson.M{}

	if data.TripCountUpdate {
		incFields["total_completed_trips"] = int32(1)
	}
	if data.BalanceDelta != 0 {
		incFields["available_balance"] = data.BalanceDelta
	}
	if data.ReturnsDelta != 0 {
		incFields["pending_returns"] = data.ReturnsDelta
	}
	if data.OutstandingReturnsReset {
		setFields["outstanding_returns"] = int64(0)
	}
	if data.Status != "" {
		setFields["status"] = data.Status
	}

	update = bson.M{"$set": setFields}
	if len(incFields) > 0 {
		update["$inc"] = incFields
	}

	if data.TripID != "" {
		tripIdHex, err := bson.ObjectIDFromHex(data.TripID)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid trip ID %q: %w", data.TripID, err)
		}

		filter["credited_trips"] = bson.M{"$ne": tripIdHex}
		update["$push"] = bson.M{"credited_trips": bson.M{
			"$each":  bson.A{tripIdHex},
			"$slice": -maxCreditedTrips,
		}}
	}

	return filter, update, nil
}

func (r *DriverRepository) UpdateDriverDetails(ctx context.Context, driverId string, data *DriverUpdateData) error {
	filter, update, err := driverDetailsUpdate(driverId, data, time.Now())
	if err != nil {
		return err
	}

	result, err := r.driverColl.UpdateOne(ctx, filter, update)
	if err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database update error")
		return err
	}
	if result.MatchedCount == 0 {
		log.Warn().
			Str("driver_id", driverId).
			Str("trip_id", data.TripID).
			Msg("Trip is already credited or its driver does not exist")
	}

	return nil
}

// resetBalancesPipeline nets cash returns against card earnings before moving
// anything to payout, so a driver is paid what they are actually owed and only
// the shortfall becomes outstanding returns.
func resetBalancesPipeline(now time.Time) mongo.Pipeline {
	return mongo.Pipeline{
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "_net_balance", Value: bson.D{{Key: "$subtract", Value: bson.A{"$available_balance", "$pending_returns"}}}},
		}}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "outstanding_returns", Value: bson.D{{Key: "$cond", Value: bson.A{
				bson.D{{Key: "$lt", Value: bson.A{"$_net_balance", int64(0)}}},
				bson.D{{Key: "$add", Value: bson.A{
					"$outstanding_returns",
					bson.D{{Key: "$subtract", Value: bson.A{"$pending_returns", "$available_balance"}}},
				}}},
				"$outstanding_returns",
			}}}},
			{Key: "available_balance", Value: bson.D{{Key: "$max", Value: bson.A{"$_net_balance", int64(0)}}}},
			{Key: "pending_returns", Value: int64(0)},
		}}},
		bson.D{{Key: "$set", Value: bson.D{
			// Transfer earnings to payout if they exceed 2000 naira
			{Key: "pending_payout", Value: bson.D{{Key: "$cond", Value: bson.A{
				bson.D{{Key: "$gt", Value: bson.A{"$available_balance", int64(200000)}}},
				bson.D{{Key: "$add", Value: bson.A{"$pending_payout", "$available_balance"}}},
				"$pending_payout",
			}}}},
			// Reset balance if earnings were transferred to payout
			{Key: "available_balance", Value: bson.D{{Key: "$cond", Value: bson.A{
				bson.D{{Key: "$gt", Value: bson.A{"$available_balance", int64(200000)}}},
				int64(0),
				"$available_balance",
			}}}},
			{Key: "updated_at", Value: now},
		}}},
		bson.D{{Key: "$unset", Value: "_net_balance"}},
	}
}

func (r *DriverRepository) BatchResetBalances(ctx context.Context) error {
	if _, err := r.driverColl.UpdateMany(ctx, bson.M{}, resetBalancesPipeline(time.Now())); err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database update error")
		return err
	}

	return nil
}

func (r *DriverRepository) GetDriversForPayout(ctx context.Context) ([]*models.DriverModel, error) {
	cursor, err := r.driverColl.Find(ctx, bson.M{"pending_payout": bson.M{"$gt": 0}})
	if err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database query error")
		return nil, err
	}
	defer cursor.Close(ctx)

	var drivers []*models.DriverModel
	if err := cursor.All(ctx, &drivers); err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database cursor error")
		return nil, err
	}

	return drivers, nil
}

// PayoutReversal describes a confirmed payout that the bank sent back.
type PayoutReversal struct {
	DriverID      string
	RecipientCode string // identifies the driver when a payout has no driver ID
	Amount        int64  // amount taken from pending_payout, including the transfer fee
	Reference     string
}

func payoutDriverFilter(driverId, recipientCode string) (bson.M, error) {
	if driverId == "" {
		return bson.M{"transfer_recipient_code": recipientCode}, nil
	}

	driverIdHex, err := bson.ObjectIDFromHex(driverId)
	if err != nil {
		return nil, fmt.Errorf("invalid driver ID %q: %w", driverId, err)
	}

	return bson.M{"_id": driverIdHex}, nil
}

// payoutConfirmationUpdate takes the paid amount off the pending payout instead of
// zeroing it, because a rollover may have added new earnings since the transfer was
// sent. Matching on payout_seq makes a repeated confirmation a no-op.
func payoutConfirmationUpdate(c *PayoutConfirmation, now time.Time) (filter, update bson.M, err error) {
	filter, err = payoutDriverFilter(c.DriverID, c.RecipientCode)
	if err != nil {
		return nil, nil, err
	}

	if c.PayoutSeq != nil {
		filter["payout_seq"] = *c.PayoutSeq
		if *c.PayoutSeq == 0 {
			// Drivers created before payouts were numbered have no payout_seq
			filter["payout_seq"] = bson.M{"$in": bson.A{int64(0), nil}}
		}
	}

	update = bson.M{
		"$inc": bson.M{"pending_payout": -c.Amount, "payout_seq": int64(1)},
		"$set": bson.M{"updated_at": now},
	}

	return filter, update, nil
}

func (r *DriverRepository) ConfirmPayout(ctx context.Context, c *PayoutConfirmation) error {
	filter, update, err := payoutConfirmationUpdate(c, time.Now())
	if err != nil {
		return err
	}

	result, err := r.driverColl.UpdateOne(ctx, filter, update)
	if err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database update error")
		return err
	}
	if result.MatchedCount == 0 {
		log.Warn().
			Str("driver_id", c.DriverID).
			Str("recipient_code", c.RecipientCode).
			Msg("Payout is already confirmed or its driver does not exist")
	}

	return nil
}

// payoutReversalUpdate returns the full amount to the pending payout, so the next
// payout run sends it again. Recording the reference makes a repeated reversal a no-op.
func payoutReversalUpdate(p *PayoutReversal, now time.Time) (filter, update bson.M, err error) {
	filter, err = payoutDriverFilter(p.DriverID, p.RecipientCode)
	if err != nil {
		return nil, nil, err
	}
	filter["reversed_payouts"] = bson.M{"$ne": p.Reference}

	update = bson.M{
		"$inc":  bson.M{"pending_payout": p.Amount},
		"$push": bson.M{"reversed_payouts": p.Reference},
		"$set":  bson.M{"updated_at": now},
	}

	return filter, update, nil
}

func (r *DriverRepository) RestorePayout(ctx context.Context, p *PayoutReversal) error {
	filter, update, err := payoutReversalUpdate(p, time.Now())
	if err != nil {
		return err
	}

	result, err := r.driverColl.UpdateOne(ctx, filter, update)
	if err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database update error")
		return err
	}
	if result.MatchedCount == 0 {
		log.Warn().
			Str("driver_id", p.DriverID).
			Str("recipient_code", p.RecipientCode).
			Str("reference", p.Reference).
			Msg("Payout reversal is already applied or its driver does not exist")
	}

	return nil
}

// ResetPendingPayout handles confirmations that don't say how much was paid.
func (r *DriverRepository) ResetPendingPayout(ctx context.Context, recipientCode string) error {
	filter := bson.M{"transfer_recipient_code": recipientCode}
	update := bson.M{
		"$set": bson.M{
			"pending_payout": int64(0),
			"updated_at":     time.Now(),
		},
	}

	if _, err := r.driverColl.UpdateOne(ctx, filter, update); err != nil {
		log.Error().Err(err).Str("collection", "drivers").Msg("Database update error")
		return err
	}

	return nil
}
