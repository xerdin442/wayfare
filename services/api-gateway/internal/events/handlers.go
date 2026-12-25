package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/api/base"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/types"
)

type GatewayEventsHandler struct {
	cfg *base.Config
}

func NewGatewayEventsHandler(c *base.Config) *GatewayEventsHandler {
	return &GatewayEventsHandler{cfg: c}
}

func (h *GatewayEventsHandler) HandleOutgoingWebsocketMessages(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	// Decoded in two steps because a forwarded push reuses the encoded data
	var msg messaging.AmqpMessage
	if err := json.Unmarshal(p.Body, &msg); err != nil {
		return messaging.Permanent(fmt.Errorf("failed to unmarshal message from gateway queue: %w", err))
	}

	var payload contracts.WebsocketMessage
	if err := json.Unmarshal(msg.Data, &payload); err != nil {
		return messaging.Permanent(fmt.Errorf("failed to unmarshal payload from %s event: %w", p.RoutingKey, err))
	}

	userId := strings.TrimPrefix(p.RoutingKey, "user.")

	// Fast path: the connection is held by this replica
	if client, online := h.cfg.Connections.Get(userId); online {
		if err := client.Send(payload); err != nil {
			return fmt.Errorf("failed to send websocket message: %v", err)
		}
		return nil
	}

	// The connection may be held by another gateway replica. Presence is shared,
	// so forward the message over Redis and let the owning replica deliver it.
	present, err := h.cfg.Cache.Exists(ctx, ws.PresenceKey(userId)).Result()
	if err != nil {
		return fmt.Errorf("failed to check websocket presence: %w", err)
	}
	if present > 0 {
		return h.forwardToConnectionOwner(ctx, userId, msg.Data)
	}

	return h.handleOfflineUser(ctx, userId, payload)
}

// forwardToConnectionOwner publishes the already-encoded websocket message to the
// replica that owns the connection.
func (h *GatewayEventsHandler) forwardToConnectionOwner(ctx context.Context, userId string, data []byte) error {
	push, err := json.Marshal(ws.RemotePush{UserID: userId, Payload: data})
	if err != nil {
		return fmt.Errorf("failed to marshal remote websocket push: %w", err)
	}

	if err := h.cfg.Cache.Publish(ctx, ws.PushChannel, push).Err(); err != nil {
		return fmt.Errorf("failed to publish remote websocket push: %w", err)
	}

	return nil
}

// handleOfflineUser deals with a message for a user that isn't connected to any
// replica. A driver trip request is re-routed to the next driver; other messages
// are transient notifications and are dropped, since the underlying state is
// persisted by the owning service.
func (h *GatewayEventsHandler) handleOfflineUser(ctx context.Context, userId string, payload contracts.WebsocketMessage) error {
	switch payload.Type {
	case string(messaging.DriverEventTripRequest):
		var response types.Trip
		dataBytes, _ := json.Marshal(payload.Data)
		if err := json.Unmarshal(dataBytes, &response); err != nil {
			return fmt.Errorf("failed to unmarshal trip_request response: %v", err)
		}

		// Find another driver if the previously matched driver is offline. The
		// driver ID is included so matching can blacklist this driver.
		driverServiceData, err := json.Marshal(messaging.AssignDriverQueuePayload{
			Trip:     response,
			DriverID: userId,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal assign_driver queue payload: %v", err)
		}

		if err := h.cfg.Queue.PublishMessage(
			ctx,
			messaging.ServicesExchange,
			messaging.TripEventDriverNotAvailable,
			messaging.AmqpMessage{Data: driverServiceData},
		); err != nil {
			return err
		}

	case string(messaging.TripEventDriverAssigned):
		var response contracts.DriverAssignedResponse
		dataBytes, _ := json.Marshal(payload.Data)
		if err := json.Unmarshal(dataBytes, &response); err != nil {
			return fmt.Errorf("failed to unmarshal driver_assigned response: %v", err)
		}

		// Abort trip if the rider is offline when a driver accepts the trip request
		tripServiceData, err := json.Marshal(messaging.TripUpdateQueuePayload{
			TripID: response.Trip.ID,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal trip_update queue payload: %v", err)
		}

		if err := h.cfg.Queue.PublishMessage(
			ctx,
			messaging.ServicesExchange,
			messaging.TripCmdAborted,
			messaging.AmqpMessage{Data: tripServiceData},
		); err != nil {
			return err
		}

		// Notify the driver that the trip has been aborted
		gatewayData, err := json.Marshal(contracts.WebsocketMessage{
			Type: string(messaging.TripCmdAborted),
		})
		if err != nil {
			return fmt.Errorf("failed to marshal websocket message: %v", err)
		}

		if err := h.cfg.Queue.PublishMessage(
			ctx,
			messaging.GatewayExchange,
			messaging.AmqpEvent(fmt.Sprintf("user.%s", response.Driver.ID)),
			messaging.AmqpMessage{Data: gatewayData},
		); err != nil {
			return err
		}

		// Update driver status
		driverServiceData, err := json.Marshal(messaging.DriverUpdateQueuePayload{
			DriverID: response.Driver.ID,
			Status:   types.DriverStatusOnline,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal driver_update queue payload: %v", err)
		}

		if err := h.cfg.Queue.PublishMessage(
			ctx,
			messaging.ServicesExchange,
			messaging.DriverCmdDetailsUpdate,
			messaging.AmqpMessage{Data: driverServiceData},
		); err != nil {
			return err
		}

		// Update analytics
		tripEvent := &models.TripEventModel{
			DriverID:     response.Driver.ID,
			DriverStatus: types.DriverStatusOnline,
		}
		if err := analytics.SendEvent(ctx, h.cfg.Queue, tripEvent); err != nil {
			return err
		}

	default:
		log.Warn().
			Str("user_id", userId).
			Str("message_type", payload.Type).
			Msg("Message dropped for offline user")
	}

	return nil
}

// StartPushSubscriber delivers websocket pushes that another replica forwarded
// over Redis. It runs for the life of the gateway.
func (h *GatewayEventsHandler) StartPushSubscriber(ctx context.Context) error {
	subscription := h.cfg.Cache.Subscribe(ctx, ws.PushChannel)
	defer subscription.Close()

	messages := subscription.Channel()
	for {
		select {
		case <-ctx.Done():
			return nil
		case message, ok := <-messages:
			if !ok {
				return nil
			}

			var push ws.RemotePush
			if err := json.Unmarshal([]byte(message.Payload), &push); err != nil {
				log.Error().Err(err).Msg("Failed to decode remote websocket push")
				continue
			}

			client, online := h.cfg.Connections.Get(push.UserID)
			if !online {
				continue
			}

			if err := client.SendRaw(push.Payload); err != nil {
				log.Warn().Err(err).Str("user_id", push.UserID).Msg("Failed to deliver remote websocket push")
			}
		}
	}
}
