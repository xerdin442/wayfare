package contracts

import (
	"fmt"
	"time"

	"github.com/xerdin442/wayfare/shared/types"
)

// WebsocketErrorType is the message type sent back when a client's request fails
const WebsocketErrorType = "error"

// TripOfferTTL is how long a driver has to accept or decline a trip request
const TripOfferTTL = 60 * time.Second

// TripOfferKey identifies the trip a driver has been offered. The driver service writes
// it when sending a trip request, and the gateway consumes it when the driver responds,
// so only the driver who was offered a trip can accept or decline it.
func TripOfferKey(tripId, driverId string) string {
	return fmt.Sprintf("trip_offer:%s:%s", tripId, driverId)
}

// PendingTripOfferKey marks a driver as deciding on an offer, so matching doesn't
// stack a second trip on them. It is cleared when the offer is claimed or expires.
func PendingTripOfferKey(driverId string) string {
	return fmt.Sprintf("pending_trip_offer:%s", driverId)
}

type WebsocketMessage struct {
	Type string `json:"type"`
	Data any    `json:"data,omitempty"`
}

type WebsocketErrorResponse struct {
	RequestType string `json:"requestType"`
	Message     string `json:"message"`
}

type TripChatRequest struct {
	TripId  string `json:"tripId"`
	Message string `json:"message"`
}

type DriverTripActionRequest struct {
	Trip types.Trip `json:"trip"`
}

// TripId is set while the driver is on a trip, and the location is forwarded to that trip's rider
type DriverLocationUpdateRequest struct {
	Coords types.Coordinate `json:"coords"`
	TripId string           `json:"tripId,omitempty"`
}

type RegionBoundsRequest struct {
	Pickup types.Coordinate `json:"pickup"`
}

type TripUpdateRequest struct {
	Trip types.Trip `json:"trip"`
}

type TripRatingRequest struct {
	TripId       string `json:"tripId"`
	Rating       int64  `json:"rating"`
	RiderComment string `json:"comment,omitempty"`
}

type DriverAssignedResponse struct {
	Driver types.Driver `json:"driver"`
	Trip   types.Trip   `json:"trip"`
}

type TripRatingRequiredResponse struct {
	TripId      string           `json:"tripId"`
	Pickup      types.Coordinate `json:"pickup"`
	Destination types.Coordinate `json:"destination"`
	Date        time.Time        `json:"date"`
}
