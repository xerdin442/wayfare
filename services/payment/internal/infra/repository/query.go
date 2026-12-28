package repo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type PaymentRepository struct {
	tripColl   *mongo.Collection
	driverColl *mongo.Collection
	txnColl    *mongo.Collection
}

type CreateTransactionData struct {
	TripID              string
	DriverID            string
	DriverRecipientCode string
	UserID              string // the rider, for ride fares
	TripRating          int32
	RiderComment        string
	Amount              int64
	ExpectedAmount      int64
	Type                types.TransactionType
	TransferFee         int64
	PayoutSeq           int64               // payouts only
	Status              types.PaymentStatus // defaults to pending
}

func NewPaymentRepository(db *mongo.Database) *PaymentRepository {
	// Trips and drivers are owned, and their validators and indexes maintained, by
	// the trip and driver services
	txnCollection, err := models.CreateTransactionsCollection(db, "transactions")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create transactions collection")
	}

	return &PaymentRepository{
		tripColl:   db.Collection("trips"),
		driverColl: db.Collection("drivers"),
		txnColl:    txnCollection,
	}
}

func (r *PaymentRepository) GetTransactionByID(ctx context.Context, txnId string) (*models.TransactionModel, error) {
	txnIdHex, err := bson.ObjectIDFromHex(txnId)
	if err != nil {
		log.Error().Err(err).Str("id", txnId).Msg("Invalid transaction ID")
		return nil, err
	}

	var transaction models.TransactionModel
	err = r.txnColl.FindOne(ctx, bson.M{"_id": txnIdHex}).Decode(&transaction)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, util.ErrDocumentNotFound
		}
		log.Error().Err(err).Str("collection", "transactions").Msg("Database query error")
		return nil, err
	}

	return &transaction, nil
}

func (r *PaymentRepository) GetTransactionByFilterID(ctx context.Context, id string) (*models.TransactionModel, error) {
	idHex, err := bson.ObjectIDFromHex(id)
	if err != nil {
		log.Error().Err(err).Str("id", id).Msg("Invalid filter ID")
		return nil, err
	}

	filter := bson.M{
		"$or": []bson.M{
			{"trip_id": idHex},
			{"driver_id": idHex},
		},
		"status": types.PaymentStatusPending,
		// Payouts also carry a driver ID, but they are never checked out
		"type": bson.M{"$ne": types.TransactionPayout},
	}

	var transaction models.TransactionModel
	err = r.txnColl.FindOne(
		ctx,
		filter,
		options.FindOne().SetSort(bson.D{{Key: "created_at", Value: -1}}),
	).Decode(&transaction)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		log.Error().Err(err).Str("collection", "transactions").Msg("Database query error")
		return nil, err
	}

	return &transaction, nil
}

func (r *PaymentRepository) CreateTransaction(ctx context.Context, data *CreateTransactionData) (string, error) {
	txn := &models.TransactionModel{
		ID:             bson.NewObjectID(),
		Amount:         data.Amount,
		ExpectedAmount: data.ExpectedAmount,
		Type:           data.Type,
		Status:         cmp.Or(data.Status, types.PaymentStatusPending),
		TripRating:     data.TripRating,
		RiderComment:   data.RiderComment,
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}

	if data.TripID != "" {
		tripIDHex, err := bson.ObjectIDFromHex(data.TripID)
		if err != nil {
			log.Error().Err(err).Str("id", data.TripID).Msg("Invalid trip ID")
			return "", err
		}

		if data.Type != types.TransactionRideFare {
			log.Error().Str("type", string(data.Type)).Msg("Invalid payload type for ride_fare transaction")
			return "", fmt.Errorf("invalid payload type for ride_fare transaction")
		}

		txn.TripID = tripIDHex
	}

	if data.UserID != "" {
		userIDHex, err := bson.ObjectIDFromHex(data.UserID)
		if err != nil {
			log.Error().Err(err).Str("id", data.UserID).Msg("Invalid user ID")
			return "", err
		}
		txn.UserID = userIDHex
	}

	if data.DriverID != "" {
		driverIDHex, err := bson.ObjectIDFromHex(data.DriverID)
		if err != nil {
			log.Error().Err(err).Str("id", data.DriverID).Msg("Invalid driver ID")
			return "", err
		}

		if data.Type != types.TransactionReturns {
			log.Error().Str("type", string(data.Type)).Msg("Invalid payload type for returns transaction")
			return "", fmt.Errorf("invalid payload type for returns transaction")
		}

		txn.DriverID = driverIDHex
	}

	if data.DriverRecipientCode != "" {
		if data.Type != types.TransactionPayout {
			log.Error().Str("type", string(data.Type)).Msg("Invalid payload type for payout transaction")
			return "", fmt.Errorf("invalid payload type for payout transaction")
		}

		txn.DriverRecipientCode = data.DriverRecipientCode
	}

	if data.TransferFee > 0 {
		txn.TransferFee = data.TransferFee
	}

	if _, err := r.txnColl.InsertOne(ctx, txn); err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database insert error")
		return "", err
	}

	return txn.ID.Hex(), nil
}

// CreatePayoutTransactions claims each payout by inserting a pending transaction for
// it. The returned IDs line up with data; an ID is empty when that payout is already
// in flight or paid, and must not be sent to the provider.
func (r *PaymentRepository) CreatePayoutTransactions(ctx context.Context, data []CreateTransactionData) ([]string, error) {
	txns := make([]*models.TransactionModel, 0, len(data))
	objectIDs := make([]bson.ObjectID, 0, len(data))
	ids := make([]string, 0, len(data))
	for _, d := range data {
		driverID, err := bson.ObjectIDFromHex(d.DriverID)
		if err != nil {
			log.Error().Err(err).Str("id", d.DriverID).Msg("Invalid driver ID")
			return nil, err
		}

		txn := &models.TransactionModel{
			ID:                  bson.NewObjectID(),
			DriverID:            driverID,
			Amount:              d.Amount,
			Type:                types.TransactionPayout,
			Status:              types.PaymentStatusPending,
			DriverRecipientCode: d.DriverRecipientCode,
			TransferFee:         d.TransferFee,
			PayoutSeq:           &d.PayoutSeq,
			CreatedAt:           time.Now(),
			UpdatedAt:           time.Now(),
		}
		txns = append(txns, txn)
		objectIDs = append(objectIDs, txn.ID)
		ids = append(ids, txn.ID.Hex())
	}

	// Unordered, so one payout that is already claimed doesn't block the others
	_, err := r.txnColl.InsertMany(ctx, txns, options.InsertMany().SetOrdered(false))
	if err == nil {
		return ids, nil
	}

	claimed, ok := duplicateInsertIndexes(err)
	if !ok {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database insert error")

		// Nothing has been sent to the provider yet. Release whatever was inserted,
		// or those payouts would look like they are in flight forever.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, delErr := r.txnColl.DeleteMany(cleanupCtx, bson.M{"_id": bson.M{"$in": objectIDs}}); delErr != nil {
			log.Error().Err(delErr).Str("collection", "transactions").Msg("Failed to release payout claims")
		}
		return nil, err
	}

	for _, i := range claimed {
		ids[i] = ""
	}

	return ids, nil
}

// duplicateInsertIndexes returns the positions of the rejected documents, or false
// if anything other than duplicate keys went wrong.
func duplicateInsertIndexes(err error) ([]int, bool) {
	var bulkErr mongo.BulkWriteException
	if !errors.As(err, &bulkErr) || bulkErr.WriteConcernError != nil || len(bulkErr.WriteErrors) == 0 {
		return nil, false
	}

	indexes := make([]int, 0, len(bulkErr.WriteErrors))
	for _, writeErr := range bulkErr.WriteErrors {
		if !mongo.IsDuplicateKeyError(writeErr.WriteError) {
			return nil, false
		}
		indexes = append(indexes, writeErr.Index)
	}

	return indexes, true
}

func (r *PaymentRepository) UpdateTransaction(ctx context.Context, txnId string, status types.PaymentStatus, provider types.PaymentProvider) error {
	txnIdHex, err := bson.ObjectIDFromHex(txnId)
	if err != nil {
		log.Error().Err(err).Str("id", txnId).Msg("Invalid transaction ID")
		return err
	}

	updateData := bson.M{
		"status":     status,
		"updated_at": time.Now().UTC(),
	}

	if provider != "" {
		updateData["provider"] = provider
	}

	update := bson.M{
		"$set": updateData,
	}

	if _, err = r.txnColl.UpdateOne(ctx, bson.M{"_id": txnIdHex}, update); err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database update error")
		return err
	}

	return nil
}

// MarkPayoutReversed records the reversal of a payout that was sent. The status stays
// "success", because changing it would release the payout's number in the unique index
// and let a repeated payout message pay it again.
func (r *PaymentRepository) MarkPayoutReversed(ctx context.Context, txnId string, provider types.PaymentProvider) error {
	txnIdHex, err := bson.ObjectIDFromHex(txnId)
	if err != nil {
		log.Error().Err(err).Str("id", txnId).Msg("Invalid transaction ID")
		return err
	}

	now := time.Now().UTC()
	update := bson.M{
		"$set": bson.M{
			"status":      types.PaymentStatusSuccess,
			"provider":    provider,
			"reversed_at": now,
			"updated_at":  now,
		},
	}

	if _, err := r.txnColl.UpdateOne(ctx, bson.M{"_id": txnIdHex}, update); err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database update error")
		return err
	}

	return nil
}

func (r *PaymentRepository) UpdateBatchTransactions(ctx context.Context, txnIDs []string, status types.PaymentStatus, provider types.PaymentProvider) error {
	var idsHex []bson.ObjectID
	for _, id := range txnIDs {
		hex, err := bson.ObjectIDFromHex(id)
		if err != nil {
			log.Error().Err(err).Str("id", id).Msg("Invalid transaction ID in batch")
			return err
		}

		idsHex = append(idsHex, hex)
	}

	update := bson.M{
		"$set": bson.M{
			"status":     status,
			"updated_at": time.Now().UTC(),
			"provider":   provider,
		},
	}

	if _, err := r.txnColl.UpdateMany(ctx, bson.M{"_id": bson.M{"$in": idsHex}}, update); err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database update error")
		return err
	}

	return nil
}

func (r *PaymentRepository) SetCheckoutSession(ctx context.Context, txnId string, provider types.PaymentProvider, checkoutURL string) error {
	txnIdHex, err := bson.ObjectIDFromHex(txnId)
	if err != nil {
		log.Error().Err(err).Str("id", txnId).Msg("Invalid transaction ID")
		return err
	}

	update := bson.M{
		"$set": bson.M{
			"provider":     provider,
			"checkout_url": checkoutURL,
			"updated_at":   time.Now().UTC(),
		},
	}

	result, err := r.txnColl.UpdateOne(
		ctx,
		bson.M{"_id": txnIdHex, "status": types.PaymentStatusPending},
		update,
	)
	if err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database update error")
		return err
	}
	if result.MatchedCount == 0 {
		return util.ErrDocumentNotFound
	}

	return nil
}

func (r *PaymentRepository) HasSuccessfulTransaction(ctx context.Context, tripId string) (bool, error) {
	tripIdHex, err := bson.ObjectIDFromHex(tripId)
	if err != nil {
		log.Error().Err(err).Str("id", tripId).Msg("Invalid trip ID")
		return false, err
	}

	count, err := r.txnColl.CountDocuments(
		ctx,
		bson.M{"trip_id": tripIdHex, "status": types.PaymentStatusSuccess},
		options.Count().SetLimit(1),
	)
	if err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database query error")
		return false, err
	}

	return count > 0, nil
}

func (r *PaymentRepository) GetPendingPayoutTransactions(ctx context.Context, recipientCodes []string) ([]*models.TransactionModel, error) {
	if len(recipientCodes) == 0 {
		return nil, nil
	}

	filter := bson.M{
		"driver_recipient_code": bson.M{"$in": recipientCodes},
		"type":                  types.TransactionPayout,
		"status":                types.PaymentStatusPending,
	}

	cursor, err := r.txnColl.Find(ctx, filter)
	if err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database query error")
		return nil, err
	}
	defer cursor.Close(ctx)

	var transactions []*models.TransactionModel
	if err := cursor.All(ctx, &transactions); err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database cursor error")
		return nil, err
	}

	return transactions, nil
}

func (r *PaymentRepository) GetRecentPayoutTransactions(ctx context.Context, recipientCode string) ([]*models.TransactionModel, error) {
	filter := bson.M{
		"driver_recipient_code": recipientCode,
		"type":                  types.TransactionPayout,
		"created_at":            bson.M{"$gte": time.Now().Add(-5 * time.Hour)},
	}

	cursor, err := r.txnColl.Find(ctx, filter)
	if err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database query error")
		return nil, err
	}
	defer cursor.Close(ctx)

	var transactions []*models.TransactionModel
	if err := cursor.All(ctx, &transactions); err != nil {
		log.Error().Err(err).Str("collection", "transactions").Msg("Database cursor error")
		return nil, err
	}

	return transactions, nil
}

func (r *PaymentRepository) GetTripByID(ctx context.Context, tripId string) (*models.TripModel, error) {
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

func (r *PaymentRepository) GetDriverByID(ctx context.Context, driverId string) (*models.DriverModel, error) {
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
