package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxChatMessageLength = 1000

// clientError is a failure the client caused, such as acting on a trip they're not on.
// Its message is sent back to the client; any other error gets a generic message.
type clientError struct {
	message string
}

func (e *clientError) Error() string { return e.message }

func newClientError(format string, args ...any) error {
	return &clientError{message: fmt.Sprintf(format, args...)}
}

var errTripNotFound = newClientError("Trip not found")

type incomingMessage struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// wsAction handles one message type. The connection's identity comes from its access
// token; IDs inside the message are only used to look up server-side state.
type wsAction func(ctx context.Context, client *ws.Client, data json.RawMessage) error

func decodeData(data json.RawMessage, v any) error {
	if err := json.Unmarshal(data, v); err != nil {
		return newClientError("Invalid message data")
	}
	return nil
}

func (h *RouteHandler) driverActions() map[string]wsAction {
	return map[string]wsAction{
		string(messaging.DriverCmdLocationUpdate):  h.handleDriverLocationUpdate,
		string(messaging.DriverCmdTripAccept):      h.handleTripAccept,
		string(messaging.DriverCmdTripDecline):     h.handleTripDecline,
		string(messaging.DriverCmdTripPickup):      h.handleTripPickup,
		string(messaging.DriverCmdStartTrip):       h.handleTripStart,
		string(messaging.DriverCmdEndTrip):         h.handleTripEnd,
		string(messaging.TripCmdCancelled):         h.handleTripCancel,
		string(messaging.PaymentEventCashReceived): h.handleCashReceived,
		string(messaging.TripEventChatMessage):     h.handleChatMessage,
	}
}

func (h *RouteHandler) riderActions() map[string]wsAction {
	return map[string]wsAction{
		string(messaging.TripCmdRegionBoundsRequest):      h.handleRegionBounds,
		string(messaging.TripCmdCancelled):                h.handleTripCancel,
		string(messaging.TripCmdRated):                    h.handleTripRating,
		string(messaging.PaymentEventCashOptionPreferred): h.handleCashOptionPreferred,
		string(messaging.TripEventChatMessage):            h.handleChatMessage,
	}
}

func (h *RouteHandler) HandleDriversConnection(c *gin.Context) {
	h.serveConnection(c, h.driverActions())
}

func (h *RouteHandler) HandleRidersConnection(c *gin.Context) {
	h.serveConnection(c, h.riderActions())
}

// serveConnection runs a WebSocket session. WebsocketGuard has already authenticated
// the caller and checked their role, so the connection is only upgraded for a valid user.
func (h *RouteHandler) serveConnection(c *gin.Context, actions map[string]wsAction) {
	ctx, span := h.cfg.Tracer.Start(c.Request.Context(), "ws.handshake")
	logger := log.Ctx(ctx)

	userId := c.MustGet("user_id").(string)
	role := c.MustGet("user_role").(types.UserRole)
	tokenExp := c.MustGet("token_exp").(time.Time)
	span.SetAttributes(attribute.String("user.id", userId), attribute.String("user.role", string(role)))

	conn, err := h.ws.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		tracing.HandleError(span, err)
		logger.Error().Err(err).Msg("WebSocket connection upgrade failed")
		span.End()
		return
	}

	client := ws.NewClient(conn, userId, role)
	go client.WritePump()

	// A newer connection for the same user replaces the older one
	if previous := h.cfg.Connections.Register(client); previous != nil {
		previous.Close(ws.CloseReplaced, "replaced by a newer connection")
	}

	// Record that the user is online, so pushes can be routed to this replica
	if err := ws.SetPresence(ctx, h.cfg.Cache, userId, client.ID); err != nil {
		logger.Error().Err(err).Msg("Failed to record websocket presence")
	}

	presenceCtx, stopPresence := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPresence()
	go h.keepPresence(presenceCtx, userId, client.ID)

	// The socket lives no longer than the token that authorised it, so a logged-out or
	// expired session can't keep receiving events. Clients reconnect with a fresh token.
	expiry := time.AfterFunc(time.Until(tokenExp), func() {
		client.Close(ws.CloseTokenExpired, "access token expired")
	})

	if role == types.RoleDriver {
		h.updateDriverStatus(ctx, userId, types.DriverStatusOnline)
	}

	// Each message gets its own trace linked to this handshake, rather than one span
	// staying open for the whole life of the connection
	handshake := trace.LinkFromContext(ctx)
	span.End()

	defer func() {
		expiry.Stop()
		client.Close(websocket.CloseNormalClosure, "")

		// A replaced connection should not mark a driver offline; its replacement is still connected
		if h.cfg.Connections.Unregister(client) {
			h.clearPresence(userId, client.ID)
			if role == types.RoleDriver {
				h.updateDriverStatus(context.WithoutCancel(ctx), userId, types.DriverStatusOffline)
			}
		}
	}()

	for {
		raw, err := client.Read()
		if err != nil {
			return
		}

		h.dispatchMessage(ctx, client, actions, raw, handshake)
	}
}

func (h *RouteHandler) dispatchMessage(ctx context.Context, client *ws.Client, actions map[string]wsAction, raw []byte, handshake trace.Link) {
	var msg incomingMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		h.sendError(ctx, client, "", newClientError("Invalid message format"))
		return
	}

	msgCtx, span := h.cfg.Tracer.Start(ctx, "ws."+string(client.Role)+"."+msg.Type,
		trace.WithNewRoot(),
		trace.WithLinks(handshake),
		trace.WithAttributes(attribute.String("user.id", client.UserID)),
	)
	defer span.End()

	action, ok := actions[msg.Type]
	if !ok {
		h.sendError(msgCtx, client, msg.Type, newClientError("Unknown message type: %s", msg.Type))
		return
	}

	if err := action(msgCtx, client, msg.Data); err != nil {
		tracing.HandleError(span, err)
		h.sendError(msgCtx, client, msg.Type, err)
	}
}

// sendError reports a failed request to the client. The connection stays open.
func (h *RouteHandler) sendError(ctx context.Context, client *ws.Client, requestType string, err error) {
	message := "Something went wrong. Please try again"

	var clientErr *clientError
	if errors.As(err, &clientErr) {
		message = clientErr.message
	} else {
		log.Ctx(ctx).Error().Err(err).Str("user_id", client.UserID).Str("message_type", requestType).Msg("WebSocket request failed")
	}

	client.Send(contracts.WebsocketMessage{
		Type: contracts.WebsocketErrorType,
		Data: contracts.WebsocketErrorResponse{RequestType: requestType, Message: message},
	})
}

// getTripForUser loads a trip and checks that the user is its rider or driver.
// If the user is neither, the trip is reported as not found.
func (h *RouteHandler) getTripForUser(ctx context.Context, tripId string, client *ws.Client) (*pb.TripDetailsResponse, error) {
	if tripId == "" {
		return nil, errTripNotFound
	}

	trip, err := h.cfg.Clients.Trip.GetTripDetails(ctx, &pb.TripDetailsRequest{TripId: tripId})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, errTripNotFound
		}
		return nil, fmt.Errorf("failed to fetch trip details: %w", err)
	}

	if client.UserID != trip.UserId && client.UserID != trip.DriverId {
		return nil, errTripNotFound
	}

	return trip, nil
}

func requireTripStatus(trip *pb.TripDetailsResponse, allowed ...types.TripStatus) error {
	if !slices.Contains(allowed, types.TripStatus(trip.Status)) {
		return newClientError("This action is unavailable while the trip is %s", trip.Status)
	}
	return nil
}

func (h *RouteHandler) publish(ctx context.Context, exchange messaging.AmqpExchange, event messaging.AmqpEvent, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal %s payload: %w", event, err)
	}
	return h.cfg.Queue.PublishMessage(ctx, exchange, event, messaging.AmqpMessage{Data: data})
}

func (h *RouteHandler) notifyUser(ctx context.Context, userId string, messageType string, data any) error {
	return h.publish(ctx, messaging.GatewayExchange, messaging.AmqpEvent("user."+userId), contracts.WebsocketMessage{
		Type: messageType,
		Data: data,
	})
}

func (h *RouteHandler) updateDriverStatus(ctx context.Context, driverId string, status types.DriverStatus) {
	logger := log.Ctx(ctx)

	if err := h.publish(ctx, messaging.ServicesExchange, messaging.DriverCmdDetailsUpdate, messaging.DriverUpdateQueuePayload{
		DriverID: driverId,
		Status:   status,
	}); err != nil {
		logger.Error().Err(err).Str("driver_id", driverId).Msg("Failed to publish driver status update")
		return
	}

	if err := analytics.SendEvent(ctx, h.cfg.Queue, &models.TripEventModel{
		DriverID:     driverId,
		DriverStatus: status,
	}); err != nil {
		logger.Error().Err(err).Str("driver_id", driverId).Msg("Failed to publish driver status analytics")
	}
}

// keepPresence refreshes the user's presence key until the connection closes, so
// the key expires shortly after a replica dies without cleaning up.
func (h *RouteHandler) keepPresence(ctx context.Context, userId, clientID string) {
	ticker := time.NewTicker(ws.PresenceRefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refreshCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := ws.RefreshPresence(refreshCtx, h.cfg.Cache, userId, clientID)
			cancel()
			if err != nil {
				log.Error().Err(err).Str("user_id", userId).Msg("Failed to refresh websocket presence")
			}
		}
	}
}

// clearPresence removes the presence key only if this connection still owns it,
// so a replaced or stale connection can't make a connected user look offline.
func (h *RouteHandler) clearPresence(userId, clientID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := ws.ClearPresence(ctx, h.cfg.Cache, userId, clientID); err != nil {
		log.Error().Err(err).Str("user_id", userId).Msg("Failed to clear websocket presence")
	}
}

// claimTripOffer consumes the offer the driver service recorded when it sent this driver
// the trip request. GETDEL makes the claim atomic, so a response can only be used once,
// and the key includes the driver ID, so only the offered driver can claim it.
func (h *RouteHandler) claimTripOffer(ctx context.Context, tripId, driverId string) (*types.Trip, error) {
	if tripId == "" {
		return nil, errTripNotFound
	}

	raw, err := h.cfg.Cache.GetDel(ctx, contracts.TripOfferKey(tripId, driverId)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, newClientError("This trip request has expired or wasn't sent to you")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to claim trip offer: %w", err)
	}

	var trip types.Trip
	if err := json.Unmarshal([]byte(raw), &trip); err != nil {
		return nil, fmt.Errorf("failed to decode trip offer: %w", err)
	}

	// The driver has responded, so their offer slot is freed for future trips.
	if err := h.cfg.Cache.Del(ctx, contracts.PendingTripOfferKey(driverId)).Err(); err != nil {
		log.Error().Err(err).Str("driver_id", driverId).Msg("Failed to clear pending driver offer")
	}

	return &trip, nil
}

// passTripToNextDriver sends the trip back for matching, skipping the given driver
func (h *RouteHandler) passTripToNextDriver(ctx context.Context, trip *types.Trip, driverId string) error {
	return h.publish(ctx, messaging.ServicesExchange, messaging.TripEventDriverNotInterested, messaging.AssignDriverQueuePayload{
		Trip:     *trip,
		DriverID: driverId,
	})
}

func (h *RouteHandler) handleDriverLocationUpdate(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.DriverLocationUpdateRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	// On a trip, the location goes to that trip's rider. The driver is deliberately left
	// out of the matching index, so their presence key expires and they aren't matched.
	if req.TripId != "" {
		trip, err := h.getTripForUser(ctx, req.TripId, client)
		if err != nil {
			return err
		}
		if err := requireTripStatus(trip, types.TripStatusMatched, types.TripStatusActive); err != nil {
			return err
		}

		return h.notifyUser(ctx, trip.UserId, string(messaging.DriverCmdLocationUpdate), types.Coordinate{
			Latitude:  req.Coords.Latitude,
			Longitude: req.Coords.Longitude,
		})
	}

	pipe := h.cfg.Cache.Pipeline()
	pipe.GeoAdd(ctx, "drivers_locations", &redis.GeoLocation{
		Name:      client.UserID,
		Longitude: req.Coords.Longitude,
		Latitude:  req.Coords.Latitude,
	})
	pipe.Set(ctx, "active_driver:"+client.UserID, 1, 10*time.Second)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("failed to update driver location: %w", err)
	}

	return nil
}

func (h *RouteHandler) handleTripDecline(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.DriverTripActionRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.claimTripOffer(ctx, req.Trip.ID, client.UserID)
	if err != nil {
		return err
	}

	return h.passTripToNextDriver(ctx, trip, client.UserID)
}

func (h *RouteHandler) handleTripAccept(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.DriverTripActionRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.claimTripOffer(ctx, req.Trip.ID, client.UserID)
	if err != nil {
		return err
	}

	// The rider may have cancelled while the request was pending
	details, err := h.cfg.Clients.Trip.GetTripDetails(ctx, &pb.TripDetailsRequest{TripId: trip.ID})
	if err != nil {
		// The offer is already used up, so without this the rider would wait on nobody
		if passErr := h.passTripToNextDriver(ctx, trip, client.UserID); passErr != nil {
			return fmt.Errorf("failed to pass trip to next driver: %w", passErr)
		}
		return fmt.Errorf("failed to fetch trip details: %w", err)
	}
	if types.TripStatus(details.Status) != types.TripStatusSearching {
		return newClientError("This trip is no longer available")
	}

	// The profile sent to the rider comes from the driver service, not the client. A driver
	// who isn't allowed to take trips (unverified or owing returns) is treated as declining.
	profile, err := h.cfg.Clients.Driver.GetDriverProfile(ctx, &pb.GetProfileRequest{UserId: client.UserID})
	if err != nil {
		if passErr := h.passTripToNextDriver(ctx, trip, client.UserID); passErr != nil {
			return fmt.Errorf("failed to pass trip to next driver: %w", passErr)
		}
		if st, ok := status.FromError(err); ok && st.Code() == codes.PermissionDenied {
			return newClientError("%s", st.Message())
		}
		return fmt.Errorf("failed to fetch driver profile: %w", err)
	}

	if err := h.publish(ctx, messaging.ServicesExchange, messaging.TripEventDriverAssigned, messaging.TripUpdateQueuePayload{
		TripID:   trip.ID,
		DriverID: client.UserID,
	}); err != nil {
		return err
	}

	trip.DriverID = client.UserID
	if err := h.notifyUser(ctx, details.UserId, string(messaging.TripEventDriverAssigned), contracts.DriverAssignedResponse{
		Driver: contracts.MapPbDriver(profile.Driver),
		Trip:   *trip,
	}); err != nil {
		return err
	}

	h.updateDriverStatus(ctx, client.UserID, types.DriverStatusBusy)
	return nil
}

func (h *RouteHandler) handleTripPickup(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripUpdateRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.getTripForUser(ctx, req.Trip.ID, client)
	if err != nil {
		return err
	}
	if err := requireTripStatus(trip, types.TripStatusMatched); err != nil {
		return err
	}

	return h.notifyUser(ctx, trip.UserId, string(messaging.TripEventDriverArrival), nil)
}

func (h *RouteHandler) handleTripStart(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripUpdateRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.getTripForUser(ctx, req.Trip.ID, client)
	if err != nil {
		return err
	}
	if err := requireTripStatus(trip, types.TripStatusMatched); err != nil {
		return err
	}

	if err := h.publish(ctx, messaging.ServicesExchange, messaging.TripCmdStarted, messaging.TripUpdateQueuePayload{
		TripID:    req.Trip.ID,
		StartedAt: time.Now(),
	}); err != nil {
		return err
	}

	return h.notifyUser(ctx, trip.UserId, string(messaging.TripCmdStarted), nil)
}

func (h *RouteHandler) handleTripEnd(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripUpdateRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.getTripForUser(ctx, req.Trip.ID, client)
	if err != nil {
		return err
	}
	if err := requireTripStatus(trip, types.TripStatusActive); err != nil {
		return err
	}

	if err := h.publish(ctx, messaging.ServicesExchange, messaging.DriverCmdEndTrip, messaging.TripUpdateQueuePayload{
		TripID:  req.Trip.ID,
		EndedAt: time.Now(),
	}); err != nil {
		return err
	}

	return h.notifyUser(ctx, trip.UserId, string(messaging.TripEventPaymentRequired), nil)
}

// handleTripCancel serves both roles. Riders can cancel while searching or matched;
// drivers only once matched. The other party is notified and a matched driver is freed.
func (h *RouteHandler) handleTripCancel(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripUpdateRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.getTripForUser(ctx, req.Trip.ID, client)
	if err != nil {
		return err
	}

	allowed := []types.TripStatus{types.TripStatusMatched}
	if client.Role == types.RoleRider {
		allowed = append(allowed, types.TripStatusSearching)
	}
	if err := requireTripStatus(trip, allowed...); err != nil {
		return err
	}

	if err := h.publish(ctx, messaging.ServicesExchange, messaging.TripCmdCancelled, messaging.TripUpdateQueuePayload{
		TripID: req.Trip.ID,
	}); err != nil {
		return err
	}

	otherParty := trip.UserId
	if client.Role == types.RoleRider {
		otherParty = trip.DriverId
	}
	if otherParty != "" {
		if err := h.notifyUser(ctx, otherParty, string(messaging.TripCmdCancelled), nil); err != nil {
			return err
		}
	}

	if trip.DriverId != "" {
		h.updateDriverStatus(ctx, trip.DriverId, types.DriverStatusOnline)
	}
	return nil
}

func (h *RouteHandler) handleCashReceived(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripUpdateRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.getTripForUser(ctx, req.Trip.ID, client)
	if err != nil {
		return err
	}
	if err := requireTripStatus(trip, types.TripStatusAwaitingPayment); err != nil {
		return err
	}

	return h.publish(ctx, messaging.ServicesExchange, messaging.PaymentEventCashReceived, messaging.CashPaymentPayload{
		TripID:  req.Trip.ID,
		RiderID: trip.UserId,
		Amount:  trip.RideFare,
	})
}

func (h *RouteHandler) handleRegionBounds(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.RegionBoundsRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	details, err := h.cfg.Clients.Trip.GetRegionBounds(ctx, &pb.RegionBoundsRequest{
		Pickup: &pb.Coordinate{
			Longitude: req.Pickup.Longitude,
			Latitude:  req.Pickup.Latitude,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to fetch region bounds: %w", err)
	}

	return client.Send(contracts.WebsocketMessage{
		Type: string(messaging.TripCmdRegionBoundsRequest),
		Data: details,
	})
}

func (h *RouteHandler) handleTripRating(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripRatingRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}
	if req.Rating < 1 || req.Rating > 5 {
		return newClientError("Rating must be between 1 and 5")
	}

	trip, err := h.getTripForUser(ctx, req.TripId, client)
	if err != nil {
		return err
	}
	if err := requireTripStatus(trip, types.TripStatusCompleted); err != nil {
		return err
	}

	return h.publish(ctx, messaging.ServicesExchange, messaging.TripCmdRated, messaging.TripUpdateQueuePayload{
		TripID:       req.TripId,
		Rating:       req.Rating,
		RiderComment: req.RiderComment,
	})
}

func (h *RouteHandler) handleCashOptionPreferred(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripUpdateRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	trip, err := h.getTripForUser(ctx, req.Trip.ID, client)
	if err != nil {
		return err
	}
	if err := requireTripStatus(trip, types.TripStatusAwaitingPayment); err != nil {
		return err
	}

	return h.notifyUser(ctx, trip.DriverId, string(messaging.PaymentEventCashOptionPreferred), nil)
}

// handleChatMessage relays a message to the other person on the trip, and keeps the
// latest 60 messages for two hours so the chat can be reloaded
func (h *RouteHandler) handleChatMessage(ctx context.Context, client *ws.Client, data json.RawMessage) error {
	var req contracts.TripChatRequest
	if err := decodeData(data, &req); err != nil {
		return err
	}

	message := strings.TrimSpace(req.Message)
	if message == "" {
		return newClientError("Message can't be empty")
	}
	if utf8.RuneCountInString(message) > maxChatMessageLength {
		return newClientError("Message can't be longer than %d characters", maxChatMessageLength)
	}

	trip, err := h.getTripForUser(ctx, req.TripId, client)
	if err != nil {
		return err
	}
	if err := requireTripStatus(trip, types.TripStatusMatched, types.TripStatusActive, types.TripStatusAwaitingPayment); err != nil {
		return err
	}

	recipient := trip.DriverId
	if client.Role == types.RoleDriver {
		recipient = trip.UserId
	}

	chatMessage := types.ChatMessage{
		Sender:    client.UserID,
		Role:      client.Role,
		Message:   message,
		Timestamp: time.Now(),
	}
	historyData, err := json.Marshal(chatMessage)
	if err != nil {
		return err
	}

	cacheKey := fmt.Sprintf("trip_chat_history:%s", req.TripId)
	pipe := h.cfg.Cache.Pipeline()
	pipe.RPush(ctx, cacheKey, historyData)
	pipe.LTrim(ctx, cacheKey, -60, -1)
	pipe.Expire(ctx, cacheKey, 2*time.Hour)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("failed to save chat message: %w", err)
	}

	return h.notifyUser(ctx, recipient, string(messaging.TripEventChatMessage), chatMessage)
}
