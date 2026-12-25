package messaging

import (
	"context"
	"errors"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace/noop"
)

type ackStub struct{}

func (ackStub) Ack(uint64, bool) error        { return nil }
func (ackStub) Nack(uint64, bool, bool) error { return nil }
func (ackStub) Reject(uint64, bool) error     { return nil }

func TestProcessDeliveryRecordsOutcomeWithoutUserIDs(t *testing.T) {
	reader := metric.NewManualReader()
	otel.SetMeterProvider(metric.NewMeterProvider(metric.WithReader(reader)))

	// A closed bus can't reach the dead-letter exchange, so failures are rejected
	bus := &RabbitMQ{closing: true, tracer: noop.NewTracerProvider().Tracer("")}
	deliver := func(userID string, err error) {
		bus.processDelivery(context.Background(), GatewayQueue,
			func(context.Context, amqp.Delivery) error { return err },
			amqp.Delivery{Acknowledger: ackStub{}, Exchange: string(GatewayExchange), RoutingKey: "user." + userID},
		)
	}
	deliver("a", nil)
	deliver("b", nil)
	deliver("c", Permanent(errors.New("bad payload")))

	var data metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &data); err != nil {
		t.Fatalf("failed to collect metrics: %v", err)
	}

	got := map[string]uint64{}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			histogram, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || m.Name != "messages.consume.duration" {
				continue
			}
			for _, point := range histogram.DataPoints {
				event, _ := point.Attributes.Value(attribute.Key("event"))
				outcome, _ := point.Attributes.Value(attribute.Key("outcome"))
				got[event.AsString()+" "+outcome.AsString()] = point.Count
			}
		}
	}

	if len(got) != 2 || got["user.* success"] != 2 || got["user.* rejected"] != 1 {
		t.Fatalf("unexpected series: %v", got)
	}
}
