package analytics

import (
	"context"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/xerdin442/wayfare/shared/messaging"
)

type AnalyticsEventHandler struct {
	conn clickhouse.Conn
}

func NewAnalyticsEventHandler(conn clickhouse.Conn) *AnalyticsEventHandler {
	return &AnalyticsEventHandler{conn: conn}
}

func (h *AnalyticsEventHandler) HandleAnalyticsEvent(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payload messaging.AnalyticsQueuePayload
	if err := messaging.DecodePayload(p, &payload); err != nil {
		return err
	}
	e := payload.Event

	insertQuery := `
		INSERT INTO trip_events (
			trip_id, region, car_package, trip_status, predicted_duration_mins,
			actual_duration_mins, distance_km, pickup_lat, pickup_lng, rating,
			transaction_ref, transaction_type, driver_id, payment_provider,
			payment_status, amount, transaction_fee, platform_split,
			driver_split, driver_tip, driver_status, timestamp
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, now())
	`

	if err := h.conn.Exec(ctx, insertQuery,
		e.TripID, e.Region, e.CarPackage, e.TripStatus, e.PredictedDurationMins,
		e.ActualDurationMins, e.DistanceKm, e.PickupLat, e.PickupLng,
		e.Rating, e.TransactionRef, e.TransactionType, e.DriverID,
		e.PaymentProvider, e.PaymentStatus, e.Amount, e.TransactionFee,
		e.PlatformSplit, e.DriverSplit, e.DriverTip, e.DriverStatus,
	); err != nil {
		return fmt.Errorf("failed to insert analytics event: %v", err)
	}

	return nil
}
