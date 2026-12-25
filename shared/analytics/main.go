package analytics

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
)

type AnalyticsConfig struct {
	ConnectionUri string
	Username      string
	Password      string
}

func SetupProvider(ctx context.Context, cfg *AnalyticsConfig) (driver.Conn, error) {
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{cfg.ConnectionUri},
		Auth: clickhouse.Auth{
			Database: "wayfare",
			Username: cfg.Username,
			Password: cfg.Password,
		},
		Settings: clickhouse.Settings{
			"max_execution_time":    60,
			"async_insert":          1,
			"wait_for_async_insert": 1,
		},
		Compression: &clickhouse.Compression{
			Method: clickhouse.CompressionLZ4,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("invalid analytics provider config: %w", err)
	}

	const maxAttempts = 8
	wait := time.Second

	var pingErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if pingErr = conn.Ping(ctx); pingErr == nil {
			break
		}
		if attempt == maxAttempts {
			break
		}

		log.Warn().Err(pingErr).Int("attempt", attempt).Msg("Waiting for analytics provider...")
		select {
		case <-ctx.Done():
			conn.Close()
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, 10*time.Second)
	}

	if pingErr != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to connect to analytics provider after %d attempts: %w", maxAttempts, pingErr)
	}

	if err := models.CreateAnalyticsTable(ctx, conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to create analytics table: %w", err)
	}

	return conn, nil
}

func SendEvent(ctx context.Context, bus messaging.MessageBus, e *models.TripEventModel) error {
	data, err := json.Marshal(messaging.AnalyticsQueuePayload{
		Event: e,
	})
	if err != nil {
		return err
	}

	if err := bus.PublishMessage(
		ctx,
		messaging.AnalyticsExchange,
		messaging.AnalyticsEventUpdate,
		messaging.AmqpMessage{Data: data},
	); err != nil {
		return err
	}

	return nil
}
