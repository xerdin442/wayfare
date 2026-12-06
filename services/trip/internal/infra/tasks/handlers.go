package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	repo "github.com/xerdin442/wayfare/services/trip/internal/infra/repository"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
)

// staleSearchTimeout is how long a trip may stay in "searching"
// before it is aborted because no driver responded.
const staleSearchTimeout = 2 * time.Minute

type TripTasksHandler struct {
	repo *repo.TripRepository
	bus  messaging.MessageBus
}

func NewTripTasksHandler(r *repo.TripRepository, b messaging.MessageBus) *TripTasksHandler {
	return &TripTasksHandler{
		repo: r,
		bus:  b,
	}
}

func (h *TripTasksHandler) HandleDriverUpdate(ctx context.Context) error {
	return h.repo.UpdateDriverRatingAndTier(ctx)
}

// AbortStaleTrips closes trips that have been searching for too long,
// so a rider never waits forever when a trip request is unanswered.
func (h *TripTasksHandler) AbortStaleTrips(ctx context.Context) error {
	trips, err := h.repo.GetStaleSearchingTrips(ctx, time.Now().Add(-staleSearchTimeout))
	if err != nil {
		return err
	}

	for _, trip := range trips {
		updated, applied, err := h.repo.UpdateTrip(ctx, trip.ID.Hex(), &repo.TripUpdateData{
			NewStatus:   types.TripStatusAborted,
			AllowedFrom: []types.TripStatus{types.TripStatusSearching},
		})
		if err != nil {
			if errors.Is(err, util.ErrInvalidTripTransition) {
				continue
			}
			log.Error().Err(err).Str("trip_id", trip.ID.Hex()).Msg("failed to abort stale trip")
			continue
		}
		if !applied {
			continue
		}

		// Notify rider of stale trip
		gatewayData, err := json.Marshal(contracts.WebsocketMessage{
			Type: string(messaging.TripEventNoDriversFound),
		})
		if err != nil {
			log.Error().Err(err).Str("trip_id", updated.ID.Hex()).Msg("failed to marshal stale trip notification")
			continue
		}

		if err := h.bus.PublishMessage(
			ctx,
			messaging.GatewayExchange,
			messaging.AmqpEvent(fmt.Sprintf("user.%s", updated.UserID.Hex())),
			messaging.AmqpMessage{Data: gatewayData},
		); err != nil {
			log.Error().Err(err).Str("trip_id", updated.ID.Hex()).Msg("failed to notify rider of stale trip")
			continue
		}

		// Update analytics
		tripEvent := &models.TripEventModel{
			TripID:     updated.ID.Hex(),
			TripStatus: types.TripStatusAborted,
		}
		if err := analytics.SendEvent(ctx, h.bus, tripEvent); err != nil {
			log.Error().Err(err).Str("trip_id", updated.ID.Hex()).Msg("failed to publish stale trip analytics")
		}
	}

	return nil
}
