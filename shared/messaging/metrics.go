package messaging

import (
	"context"
	"time"

	"github.com/xerdin442/wayfare/shared/metrics"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	outcomeSuccess      = "success"
	outcomeError        = "error"
	outcomeDeadLettered = "dead_lettered"
	outcomeRejected     = "rejected"
)

var (
	consumeDuration = metrics.NewDuration("messages.consume.duration", "Time taken to handle a message, including retries")
	publishedTotal  = metrics.NewCounter("messages.published", "Messages published to RabbitMQ")
)

// eventLabel hides the user ID in gateway routing keys, which would otherwise create
// a time series for every user.
func eventLabel(exchange, routingKey string) string {
	if exchange == string(GatewayExchange) {
		return "user.*"
	}
	return routingKey
}

func recordConsumed(ctx context.Context, queue AmqpQueue, exchange, routingKey, outcome string, start time.Time) {
	consumeDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
		attribute.String("queue", string(queue)),
		attribute.String("event", eventLabel(exchange, routingKey)),
		attribute.String("outcome", outcome),
	))
}

func recordPublished(ctx context.Context, exchange AmqpExchange, routingKey AmqpEvent, err error) {
	outcome := outcomeSuccess
	if err != nil {
		outcome = outcomeError
	}

	publishedTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("exchange", string(exchange)),
		attribute.String("event", eventLabel(string(exchange), string(routingKey))),
		attribute.String("outcome", outcome),
	))
}
