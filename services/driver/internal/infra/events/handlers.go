package events

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
	repo "github.com/xerdin442/wayfare/services/driver/internal/infra/repository"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/types"
)

type driverRepository interface {
	GetDriverByID(ctx context.Context, driverId string) (*models.DriverModel, error)
	GetEligibleDriverIDs(ctx context.Context, driverIDs []string, packageSlug types.CarPackage) ([]string, error)
	UpdateDriverDetails(ctx context.Context, driverId string, data *repo.DriverUpdateData) error
	ConfirmPayout(ctx context.Context, c *repo.PayoutConfirmation) error
	RestorePayout(ctx context.Context, p *repo.PayoutReversal) error
	ResetPendingPayout(ctx context.Context, recipientCode string) error
}

type DriverEventsHandler struct {
	repo  driverRepository
	cache *redis.Client
	bus   messaging.MessageBus
}

func NewDriverEventsHandler(r driverRepository, b messaging.MessageBus, c *redis.Client) *DriverEventsHandler {
	return &DriverEventsHandler{
		repo:  r,
		cache: c,
		bus:   b,
	}
}

func splitForTier(rideFare int64, tier types.DriverTier) int64 {
	var splitRate float64
	switch tier {
	case types.TierGold:
		splitRate = 0.85
	case types.TierSilver:
		splitRate = 0.75
	case types.TierBronze:
		splitRate = 0.70
	default:
		splitRate = 0.70
	}

	driverSplit := int64(float64(rideFare) * splitRate)
	return ((driverSplit + 5) / 10) * 10
}

func (h *DriverEventsHandler) calculateDriverSplit(ctx context.Context, driverID string, rideFare int64) (int64, error) {
	driver, err := h.repo.GetDriverByID(ctx, driverID)
	if err != nil {
		return 0, err
	}

	return splitForTier(rideFare, driver.Tier), nil
}

type driverUpdateDeltas struct {
	balanceDelta    int64
	returnsDelta    int64
	driverSplit     int64
	platformSplit   int64
	recordAnalytics bool
}

// calculateDriverDeltas derives the balance and returns changes from an update.
// Card trips credit available_balance with the driver's split and tip; cash trips
// leave the driver holding the fare and only make them owe the platform commission.
// Cash tips never pass through the platform, so they are excluded from returns.
func calculateDriverDeltas(payload messaging.DriverUpdateQueuePayload, driverSplit int64) driverUpdateDeltas {
	deltas := driverUpdateDeltas{driverSplit: driverSplit}
	if payload.RideFare <= 0 {
		return deltas
	}

	switch {
	case payload.BalanceUpdate:
		deltas.balanceDelta = driverSplit + payload.Tip
		deltas.platformSplit = payload.RideFare - driverSplit - payload.TransactionFee
	case payload.PendingReturnsUpdate:
		deltas.returnsDelta = payload.RideFare - driverSplit
		deltas.platformSplit = payload.RideFare - driverSplit
	default:
		return deltas
	}

	deltas.recordAnalytics = true
	return deltas
}

func (h *DriverEventsHandler) FindAndAssignDriver(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payload messaging.AssignDriverQueuePayload
	if err := messaging.DecodePayload(p, &payload); err != nil {
		return err
	}

	// Send malformed trip to DLQ
	geometry := payload.Trip.SelectedFare.Route.Geometry
	if len(geometry) == 0 || geometry[0] == nil || len(geometry[0].Coordinates) == 0 || geometry[0].Coordinates[0] == nil {
		return messaging.Permanent(fmt.Errorf("trip %s has no pickup coordinates", payload.Trip.ID))
	}

	// Find available drivers within 5km of the trip request
	pickup := geometry[0].Coordinates[0]
	nearbyDrivers, err := h.cache.GeoSearch(ctx, "drivers_locations", &redis.GeoSearchQuery{
		Longitude:  pickup.Longitude,
		Latitude:   pickup.Latitude,
		Radius:     5,
		RadiusUnit: "km",
		Sort:       "ASC",
		Count:      50,
	}).Result()
	if err != nil {
		return fmt.Errorf("failed to find nearby drivers: %v", err)
	}

	// Blacklist declined or unavailable drivers, so the same driver isn't picked
	// again while their presence key is still alive.
	cacheKey := fmt.Sprintf("blacklisted_drivers:%s", payload.Trip.ID)
	skipDriver := p.RoutingKey == string(messaging.TripEventDriverNotInterested) ||
		p.RoutingKey == string(messaging.TripEventDriverNotAvailable)
	if skipDriver && payload.DriverID != "" {
		if err := h.cache.SAdd(ctx, cacheKey, payload.DriverID).Err(); err != nil {
			return fmt.Errorf("failed to blacklist unavailable driver: %v", err)
		}

		if err := h.cache.Expire(ctx, cacheKey, 15*time.Minute).Err(); err != nil {
			return fmt.Errorf("failed to set expiry on blacklisted drivers: %v", err)
		}

		// The driver is no longer deciding on this trip, so free their offer slot.
		h.releaseOffer(ctx, payload.Trip.ID, payload.DriverID)
	}

	// Fetch blacklisted drivers
	blacklistedDrivers, err := h.cache.SMembers(ctx, cacheKey).Result()
	if err != nil {
		return fmt.Errorf("failed to fetch blacklisted drivers: %v", err)
	}

	// Check active presence and pending offers for nearby drivers
	pipe := h.cache.Pipeline()
	presenceCmds := make([]*redis.IntCmd, len(nearbyDrivers))
	pendingOfferCmds := make([]*redis.IntCmd, len(nearbyDrivers))
	for i, driverID := range nearbyDrivers {
		presenceCmds[i] = pipe.Exists(ctx, "active_driver:"+driverID)
		pendingOfferCmds[i] = pipe.Exists(ctx, contracts.PendingTripOfferKey(driverID))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("failed to check driver availability: %v", err)
	}

	// Filter nearby drivers
	var candidates []string
	var staleIDs []any
	for i, driverID := range nearbyDrivers {
		if presenceCmds[i].Val() == 0 {
			staleIDs = append(staleIDs, driverID)
			continue
		}
		// A driver with a live offer is already deciding on another trip.
		if pendingOfferCmds[i].Val() > 0 {
			continue
		}
		if !slices.Contains(blacklistedDrivers, driverID) {
			candidates = append(candidates, driverID)
		}
	}

	// Remove inactive drivers from location tracker
	if len(staleIDs) > 0 {
		if err := h.cache.ZRem(ctx, "drivers_locations", staleIDs...).Err(); err != nil {
			log.Error().Err(err).Msg("failed to remove inactive drivers from location tracker")
		}
	}

	// Get eligible driver (package, online, verified, no outstanding returns)
	eligibleDrivers, err := h.repo.GetEligibleDriverIDs(ctx, candidates, payload.Trip.SelectedFare.PackageSlug)
	if err != nil {
		return fmt.Errorf("failed to find eligible drivers: %v", err)
	}

	// Reserve the first driver whose offer slot is still free.
	targetDriverID := ""
	for _, driverID := range eligibleDrivers {
		reserved, err := h.cache.SetNX(ctx, contracts.PendingTripOfferKey(driverID), payload.Trip.ID, contracts.TripOfferTTL).Result()
		if err != nil {
			return fmt.Errorf("failed to reserve driver offer: %v", err)
		}
		if reserved {
			targetDriverID = driverID
			break
		}
	}

	// No drivers found
	if targetDriverID == "" {
		log.Warn().Str("trip_id", payload.Trip.ID).Msg("no drivers available for this trip")

		// Update trip status
		tripServiceData, err := json.Marshal(messaging.TripUpdateQueuePayload{
			TripID: payload.Trip.ID,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal trip_update queue payload: %v", err)
		}

		if err := h.bus.PublishMessage(
			ctx,
			messaging.ServicesExchange,
			messaging.TripEventNoDriversFound,
			messaging.AmqpMessage{Data: tripServiceData},
		); err != nil {
			return fmt.Errorf("failed to publish %s event: %v", messaging.TripEventNoDriversFound, err)
		}

		// Notify the rider there are no available drivers
		gatewayData, err := json.Marshal(contracts.WebsocketMessage{
			Type: string(messaging.TripEventNoDriversFound),
		})
		if err != nil {
			return fmt.Errorf("failed to marshal websocket message: %v", err)
		}

		if err := h.bus.PublishMessage(
			ctx,
			messaging.GatewayExchange,
			messaging.AmqpEvent(fmt.Sprintf("user.%s", payload.Trip.UserID)),
			messaging.AmqpMessage{Data: gatewayData},
		); err != nil {
			return fmt.Errorf("failed to publish gateway event: %v", err)
		}

		return nil
	}

	// Record the offer first, so the assigned driver's action can be verified against it
	offer, err := json.Marshal(payload.Trip)
	if err != nil {
		h.releaseOffer(ctx, payload.Trip.ID, targetDriverID)
		return fmt.Errorf("failed to marshal trip offer: %v", err)
	}
	if err := h.cache.Set(ctx, contracts.TripOfferKey(payload.Trip.ID, targetDriverID), offer, contracts.TripOfferTTL).Err(); err != nil {
		h.releaseOffer(ctx, payload.Trip.ID, targetDriverID)
		return fmt.Errorf("failed to store trip offer: %v", err)
	}

	// Send trip request to eligible driver
	data, err := json.Marshal(contracts.WebsocketMessage{
		Type: string(messaging.DriverEventTripRequest),
		Data: payload.Trip,
	})
	if err != nil {
		h.releaseOffer(ctx, payload.Trip.ID, targetDriverID)
		return fmt.Errorf("failed to marshal websocket message: %v", err)
	}

	if err := h.bus.PublishMessage(
		ctx,
		messaging.GatewayExchange,
		messaging.AmqpEvent(fmt.Sprintf("user.%s", targetDriverID)),
		messaging.AmqpMessage{Data: data},
	); err != nil {
		h.releaseOffer(ctx, payload.Trip.ID, targetDriverID)
		return fmt.Errorf("failed to publish gateway event: %v", err)
	}

	return nil
}

func (h *DriverEventsHandler) releaseOffer(ctx context.Context, tripID, driverID string) {
	if err := h.cache.Del(
		ctx,
		contracts.TripOfferKey(tripID, driverID),
		contracts.PendingTripOfferKey(driverID),
	).Err(); err != nil {
		log.Error().Err(err).
			Str("trip_id", tripID).
			Str("driver_id", driverID).
			Msg("failed to release driver offer")
	}
}

func (h *DriverEventsHandler) HandlePayoutReversal(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payload messaging.PayoutReversalPayload
	if err := messaging.DecodePayload(p, &payload); err != nil {
		return err
	}

	if payload.Amount <= 0 || payload.Reference == "" || (payload.DriverID == "" && payload.RecipientCode == "") {
		return messaging.Permanent(fmt.Errorf("incomplete payload for %s event", p.RoutingKey))
	}

	return h.repo.RestorePayout(ctx, &repo.PayoutReversal{
		DriverID:      payload.DriverID,
		RecipientCode: payload.RecipientCode,
		Amount:        payload.Amount,
		Reference:     payload.Reference,
	})
}

func (h *DriverEventsHandler) HandleDriverUpdate(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payload messaging.DriverUpdateQueuePayload
	if err := messaging.DecodePayload(p, &payload); err != nil {
		return err
	}

	// Payout confirmations are handled before any driver lookup, because older
	// payouts only identify the driver by recipient code.
	if payload.PayoutAmount > 0 {
		return h.repo.ConfirmPayout(ctx, &repo.PayoutConfirmation{
			DriverID:      payload.DriverID,
			RecipientCode: payload.RecipientCode,
			Amount:        payload.PayoutAmount,
			PayoutSeq:     payload.PayoutSeq,
		})
	}
	if payload.RecipientCode != "" {
		return h.repo.ResetPendingPayout(ctx, payload.RecipientCode)
	}

	if payload.DriverID == "" {
		return fmt.Errorf("driver update for %s has no driver id", p.RoutingKey)
	}

	// Only monetary updates need the driver's tier, so status-only updates never
	// depend on this read.
	var driverSplit int64
	if payload.RideFare > 0 {
		split, err := h.calculateDriverSplit(ctx, payload.DriverID, payload.RideFare)
		if err != nil {
			return err
		}
		driverSplit = split
	}

	deltas := calculateDriverDeltas(payload, driverSplit)

	updateData := &repo.DriverUpdateData{
		TripID:                  payload.TripID,
		Status:                  payload.Status,
		TripCountUpdate:         payload.TripCountUpdate,
		BalanceDelta:            deltas.balanceDelta,
		ReturnsDelta:            deltas.returnsDelta,
		OutstandingReturnsReset: payload.OutstandingReturnsReset,
	}
	if err := h.repo.UpdateDriverDetails(ctx, payload.DriverID, updateData); err != nil {
		return err
	}

	// Status-only updates carry no money, so they would only add empty rows.
	if !deltas.recordAnalytics {
		return nil
	}

	tripEvent := &models.TripEventModel{
		DriverID:      payload.DriverID,
		DriverSplit:   decimal.New(deltas.driverSplit, -2),
		PlatformSplit: decimal.New(deltas.platformSplit, -2),
	}
	return analytics.SendEvent(ctx, h.bus, tripEvent)
}
