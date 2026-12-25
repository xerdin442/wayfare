package telemetry

import (
	"context"

	"github.com/xerdin442/wayfare/shared/metrics"
	"github.com/xerdin442/wayfare/shared/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var settledTotal = metrics.NewCounter("payments.settled", "Transactions that reached a final status")

// RecordSettled counts transactions once their final status has been stored.
func RecordSettled(ctx context.Context, txnType types.TransactionType, provider types.PaymentProvider, status types.PaymentStatus, count int) {
	settledTotal.Add(ctx, int64(count), metric.WithAttributes(
		attribute.String("type", string(txnType)),
		attribute.String("provider", string(provider)),
		attribute.String("status", string(status)),
	))
}
