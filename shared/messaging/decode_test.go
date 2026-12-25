package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/xerdin442/wayfare/shared/retry"
)

func envelope(t *testing.T, data string) []byte {
	t.Helper()
	body, err := json.Marshal(AmqpMessage{Data: []byte(data)})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestDecodePayload(t *testing.T) {
	var out CashPaymentPayload
	err := DecodePayload(AmqpDeliveryPayload{
		RoutingKey: string(PaymentEventCashReceived),
		Body:       envelope(t, `{"trip_id":"t1","rider_id":"r1","amount":150000}`),
	}, &out)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.TripID != "t1" || out.RiderID != "r1" || out.Amount != 150000 {
		t.Fatalf("unexpected payload %+v", out)
	}
}

func TestDecodePayload_MalformedIsPermanent(t *testing.T) {
	cases := map[string][]byte{
		"bad envelope": []byte("not json"),
		"bad payload":  envelope(t, `{"amount":"not a number"}`),
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			var out CashPaymentPayload
			err := DecodePayload(AmqpDeliveryPayload{RoutingKey: "k", Body: body}, &out)
			if err == nil || !retry.IsPermanent(err) {
				t.Fatalf("expected a permanent error, got %v", err)
			}
		})
	}
}

func TestEventWorker_UnhandledEventIsPermanent(t *testing.T) {
	bus := &stubBus{}
	worker := NewEventWorker(bus, TripUpdateQueue)
	if err := worker.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	err := bus.handler(context.Background(), amqp.Delivery{RoutingKey: "trip.event.unknown"})
	if !retry.IsPermanent(err) {
		t.Fatalf("expected an unroutable message to be a permanent failure, got %v", err)
	}
}

func TestDeadLetterHeaders(t *testing.T) {
	original := amqp.Table{"traceparent": "00-abc-def-01"}
	msg := amqp.Delivery{
		Exchange:   string(ServicesExchange),
		RoutingKey: string(TripCmdCompleted),
		Headers:    original,
	}
	cause := Permanent(errors.New("malformed payload"))

	headers := deadLetterHeaders(TripUpdateQueue, msg, cause, 1)

	want := map[string]any{
		"traceparent":          "00-abc-def-01",
		"x-death-reason":       "malformed payload",
		"x-origin-exchange":    string(ServicesExchange),
		"x-origin-routing-key": string(TripCmdCompleted),
		"x-origin-queue":       string(TripUpdateQueue),
		"x-retry-count":        int32(1),
		"x-permanent-failure":  true,
	}
	for k, v := range want {
		if headers[k] != v {
			t.Errorf("header %s: expected %v, got %v", k, v, headers[k])
		}
	}
	if _, ok := headers["x-failed-at"]; !ok {
		t.Error("expected x-failed-at to be set")
	}
	if err := headers.Validate(); err != nil {
		t.Fatalf("headers must be encodable by the broker client: %v", err)
	}

	// The delivery's own headers must not be modified
	if _, ok := original["x-death-reason"]; ok {
		t.Fatal("expected the original delivery headers to be left unchanged")
	}
}
