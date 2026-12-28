package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
	repo "github.com/xerdin442/wayfare/services/trip/internal/infra/repository"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
)

type tripRepository interface {
	UpdateTrip(ctx context.Context, tripId string, data *repo.TripUpdateData) (*models.TripModel, bool, error)
	ClearDriverCredit(ctx context.Context, tripId string) error
}

type TripEventsHandler struct {
	repo tripRepository
	bus  messaging.MessageBus
}

func NewTripEventsHandler(r tripRepository, b messaging.MessageBus) *TripEventsHandler {
	return &TripEventsHandler{
		repo: r,
		bus:  b,
	}
}

func (h *TripEventsHandler) HandleTripUpdate(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payload messaging.TripUpdateQueuePayload
	if err := messaging.DecodePayload(p, &payload); err != nil {
		return err
	}

	if payload.Rating < 0 || payload.Rating > 5 {
		return messaging.Permanent(fmt.Errorf("invalid rating %d for %s event", payload.Rating, p.RoutingKey))
	}

	updateData, completed, err := buildTripUpdate(messaging.AmqpEvent(p.RoutingKey), &payload)
	if err != nil {
		return err
	}

	updatedTrip, applied, err := h.repo.UpdateTrip(ctx, payload.TripID, updateData)
	if err != nil {
		if errors.Is(err, util.ErrInvalidTripTransition) {
			// Duplicate or out-of-order events must not reopen a trip or credit twice.
			log.Warn().Err(err).Str("trip_id", payload.TripID).Str("event", p.RoutingKey).Msg("ignoring invalid trip transition...")
			return nil
		}
		return err
	}

	driverID := ""
	if !updatedTrip.DriverID.IsZero() {
		driverID = updatedTrip.DriverID.Hex()
	}

	// A duplicate or already-processed event has no side effects, unless an earlier
	// attempt completed the trip but couldn't finish crediting the driver.
	credit := updatedTrip.DriverCredit
	if !applied && (!completed || credit == nil) {
		return nil
	}

	var driverStatus types.DriverStatus

	if completed {
		driverStatus = types.DriverStatusOnline

		if driverID == "" {
			log.Warn().Str("trip_id", payload.TripID).Msg("Completed trip has no driver to credit")
		} else if credit != nil {
			// The stored credit is used because the event may be a repeat with other details
			driverUpdate := messaging.DriverUpdateQueuePayload{
				DriverID:        driverID,
				TripID:          payload.TripID,
				TripCountUpdate: true,
				RideFare:        updatedTrip.RideFare,
				Tip:             credit.Tip,
				Status:          driverStatus,
				TransactionFee:  credit.TransactionFee,
			}
			if credit.CashPayment {
				driverUpdate.PendingReturnsUpdate = true
			} else {
				driverUpdate.BalanceUpdate = true
			}

			driverServiceData, err := json.Marshal(driverUpdate)
			if err != nil {
				return fmt.Errorf("failed to marshal driver_update queue payload: %v", err)
			}

			if err := h.bus.PublishMessage(
				ctx,
				messaging.ServicesExchange,
				messaging.DriverCmdDetailsUpdate,
				messaging.AmqpMessage{Data: driverServiceData},
			); err != nil {
				return fmt.Errorf("failed to publish driver update: %w", err)
			}
		}

		gatewayData, err := json.Marshal(contracts.WebsocketMessage{
			Type: string(messaging.TripCmdCompleted),
		})
		if err != nil {
			return fmt.Errorf("failed to marshal websocket message: %v", err)
		}

		if driverID != "" {
			if err := h.bus.PublishMessage(
				ctx,
				messaging.GatewayExchange,
				messaging.AmqpEvent(fmt.Sprintf("user.%s", driverID)),
				messaging.AmqpMessage{Data: gatewayData},
			); err != nil {
				return fmt.Errorf("failed to notify driver of completion: %w", err)
			}
		}
	}

	// Update analytics
	var actualDuration decimal.Decimal
	if !payload.EndedAt.IsZero() && !updatedTrip.StartedAt.IsZero() && updatedTrip.StartedAt.Before(payload.EndedAt) {
		actualDuration = decimal.NewFromFloat(payload.EndedAt.Sub(updatedTrip.StartedAt).Minutes())
	}

	tripEvent := &models.TripEventModel{
		TripID:             payload.TripID,
		DriverID:           driverID,
		DriverStatus:       driverStatus,
		TripStatus:         updatedTrip.Status,
		Rating:             payload.Rating,
		ActualDurationMins: actualDuration,
		DriverTip:          decimal.New(payload.DriverTip, -2),
	}
	if err := analytics.SendEvent(ctx, h.bus, tripEvent); err != nil {
		return err
	}

	// Cleared last, so a failure above is retried from the start. The driver service
	// credits each trip once, so sending the credit again is safe.
	if completed {
		if err := h.repo.ClearDriverCredit(ctx, payload.TripID); err != nil {
			log.Warn().Err(err).Str("trip_id", payload.TripID).Msg("Driver was credited but the credit is still marked as unsent")
		}
	}

	return nil
}

// buildTripUpdate turns an event into a status transition and the states it may
// come from. Ratings are recorded without changing the trip's status.
func buildTripUpdate(event messaging.AmqpEvent, payload *messaging.TripUpdateQueuePayload) (*repo.TripUpdateData, bool, error) {
	base := &repo.TripUpdateData{
		DriverTip:    payload.DriverTip,
		RiderComment: payload.RiderComment,
		Rating:       int32(payload.Rating),
	}

	switch event {
	case messaging.TripEventNoDriversFound:
		base.NewStatus = types.TripStatusAborted
		base.AllowedFrom = []types.TripStatus{types.TripStatusSearching}
	case messaging.TripCmdAborted:
		base.NewStatus = types.TripStatusAborted
		base.AllowedFrom = []types.TripStatus{types.TripStatusSearching, types.TripStatusMatched}
	case messaging.TripEventDriverAssigned:
		base.NewStatus = types.TripStatusMatched
		base.AllowedFrom = []types.TripStatus{types.TripStatusSearching}
		base.DriverID = payload.DriverID
	case messaging.TripCmdStarted:
		base.NewStatus = types.TripStatusActive
		base.AllowedFrom = []types.TripStatus{types.TripStatusMatched}
		base.StartedAt = payload.StartedAt
	case messaging.DriverCmdEndTrip:
		base.NewStatus = types.TripStatusAwaitingPayment
		base.AllowedFrom = []types.TripStatus{types.TripStatusActive}
		base.EndedAt = payload.EndedAt
	case messaging.TripCmdCancelled:
		base.NewStatus = types.TripStatusCancelled
		base.AllowedFrom = []types.TripStatus{types.TripStatusSearching, types.TripStatusMatched}
	case messaging.TripCmdCompleted:
		base.NewStatus = types.TripStatusCompleted
		base.AllowedFrom = []types.TripStatus{types.TripStatusAwaitingPayment}
		base.DriverCredit = &models.DriverCredit{
			CashPayment:    payload.CashPayment,
			Tip:            payload.DriverTip,
			TransactionFee: payload.TransactionFee,
		}
		return base, true, nil
	case messaging.TripCmdRated:
		if payload.Rating < 1 || payload.Rating > 5 {
			return nil, false, messaging.Permanent(fmt.Errorf("invalid rating %d for %s event", payload.Rating, event))
		}
		base.AllowedFrom = []types.TripStatus{types.TripStatusCompleted}
	default:
		return nil, false, messaging.Permanent(fmt.Errorf("unknown event type received in trip update queue: %s", event))
	}

	return base, false, nil
}
