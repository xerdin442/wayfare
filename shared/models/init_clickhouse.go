package models

import (
	"context"
	"fmt"
	"slices"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// categoricalColumns were once Enums. Every event is a partial row, so most of
// these arrive empty, and "" isn't a member of any Enum, which made ClickHouse
// reject the insert. LowCardinality(String) accepts "" and keeps the storage and
// query benefits.
var categoricalColumns = []string{
	"trip_status",
	"transaction_type",
	"payment_provider",
	"payment_status",
	"driver_status",
}

func CreateAnalyticsTable(ctx context.Context, conn clickhouse.Conn) error {
	queryDdl := `
		CREATE TABLE IF NOT EXISTS trip_events (
			trip_id                 String,
			region                  String,
			car_package             String,
			trip_status             LowCardinality(String),
			predicted_duration_mins Decimal(10, 2),
			actual_duration_mins    Decimal(10, 2),
			distance_km             Decimal(10, 2),
			pickup_lat              Float64,
			pickup_lng              Float64,
			rating                  UInt64,
			transaction_ref         String,
			transaction_type        LowCardinality(String),
			driver_id               String,
			payment_provider        LowCardinality(String),
			payment_status          LowCardinality(String),
			amount                  Decimal(10, 2),
			transaction_fee         Decimal(10, 2),
			platform_split          Decimal(10, 2),
			driver_split            Decimal(10, 2),
			driver_tip              Decimal(10, 2),
			driver_status           LowCardinality(String),
			timestamp               DateTime
		) ENGINE = MergeTree()
		PARTITION BY toYYYYMM(timestamp)
		ORDER BY (trip_id, driver_id, transaction_ref, timestamp)
	`

	if err := conn.Exec(ctx, queryDdl); err != nil {
		return err
	}

	return migrateEnumColumns(ctx, conn)
}

// migrateEnumColumns converts the Enum columns of a table created before
// categoricalColumns to LowCardinality(String). Columns already converted are
// skipped, so this is a no-op after the first run.
func migrateEnumColumns(ctx context.Context, conn clickhouse.Conn) error {
	rows, err := conn.Query(ctx, `
		SELECT name FROM system.columns
		WHERE database = currentDatabase() AND table = 'trip_events' AND type LIKE 'Enum%'
	`)
	if err != nil {
		return fmt.Errorf("failed to read trip_events columns: %w", err)
	}
	defer rows.Close()

	var pending []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("failed to scan trip_events column: %w", err)
		}
		// Only columns this code owns, since the name is interpolated into DDL
		if slices.Contains(categoricalColumns, name) {
			pending = append(pending, name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to read trip_events columns: %w", err)
	}

	for _, name := range pending {
		alter := fmt.Sprintf("ALTER TABLE trip_events MODIFY COLUMN %s LowCardinality(String)", name)
		if err := conn.Exec(ctx, alter); err != nil {
			return fmt.Errorf("failed to convert %s to LowCardinality(String): %w", name, err)
		}
	}

	return nil
}
