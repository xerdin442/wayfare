package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/shared/retry"
	"github.com/xerdin442/wayfare/shared/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type RabbitMQ struct {
	conn    *amqp.Connection
	channel *amqp.Channel
	tracer  trace.Tracer
}

func NewRabbitMQ(uri string) *RabbitMQ {
	_, err := amqp.ParseURI(uri)
	if err != nil {
		log.Fatal().Err(err).Msg("Invalid AMQP connection URI")
	}

	var conn *amqp.Connection
	var dialErr error

	for range 20 {
		conn, dialErr = amqp.Dial(uri)
		if dialErr == nil {
			break
		}

		log.Warn().Err(dialErr).Msg("Waiting for RabbitMQ...")
		time.Sleep(10 * time.Second)
	}

	if dialErr != nil {
		log.Fatal().Err(dialErr).Msg("Failed to connect to RabbitMQ")
	}

	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		log.Fatal().Err(err).Msg("Failed to create messaging channel")
	}

	rmq := &RabbitMQ{
		conn:    conn,
		channel: ch,
		tracer:  tracing.GetTracer("rabbitmq"),
	}

	if err := rmq.setupExchangesAndQueues(); err != nil {
		rmq.Close()
		log.Fatal().Err(err).Msg("Failed to setup exchanges and queues")
	}

	return rmq
}

func (r *RabbitMQ) ConsumeMessages(ctx context.Context, queueName AmqpQueue, handler func(context.Context, amqp.Delivery) error) error {
	// Ensure fair dispatch
	err := r.channel.Qos(
		1,     // prefetchCount
		0,     // prefetchSize
		false, // global
	)
	if err != nil {
		return fmt.Errorf("failed to set QoS for %s queue: %w", queueName, err)
	}

	msgs, err := r.channel.Consume(
		string(queueName), // queue
		"",                // consumer
		false,             // auto-ack
		false,             // exclusive
		false,             // no-local
		false,             // no-wait
		nil,               // args
	)
	if err != nil {
		return fmt.Errorf("failed to consume from %s queue: %w", queueName, err)
	}

	// Process one message at a time. Cancelling the context stops the loop after
	// the in-flight message, so handlers finish before the worker returns.
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-msgs:
			if !ok {
				return nil
			}
			r.processDelivery(ctx, queueName, handler, msg)
		}
	}
}

// processDelivery handles one message and ends its span before the next delivery.
func (r *RabbitMQ) processDelivery(parent context.Context, queueName AmqpQueue, handler func(context.Context, amqp.Delivery) error, msg amqp.Delivery) {
	// Extract trace context from message headers
	carrier := tracing.AmqpHeadersCarrier(msg.Headers)
	// Detach from cancellation so an in-flight handler can finish during shutdown
	ctx := otel.GetTextMapPropagator().Extract(context.WithoutCancel(parent), carrier)

	ctx, span := r.tracer.Start(ctx, "rabbitmq.consume",
		trace.WithAttributes(
			attribute.String("message.destination", msg.Exchange),
			attribute.String("message.routing_key", msg.RoutingKey),
		),
	)
	defer span.End()

	cfg := retry.DefaultConfig()
	retryErr := retry.WithBackoff(ctx, cfg, func() error {
		return handler(ctx, msg)
	})

	if retryErr != nil {
		tracing.HandleError(span, retryErr)
		log.Warn().Err(retryErr).Str("routing_key", string(msg.RoutingKey)).Msgf("Failed to consume message from %s queue", queueName)

		// Attach failure details to trace context
		headers := amqp.Table{}
		if msg.Headers != nil {
			headers = msg.Headers
		}

		headers["x-death-reason"] = retryErr.Error()
		headers["x-origin-exchange"] = msg.Exchange
		headers["x-origin-routing-key"] = msg.RoutingKey
		headers["x-retry-count"] = cfg.MaxRetries
		msg.Headers = headers

		// Reject message without requeue and send to the DLQ
		if err := msg.Reject(false); err != nil {
			tracing.HandleError(span, err)
			log.Warn().Err(err).Str("routing_key", string(msg.RoutingKey)).Msg("Failed to send message to DLQ")
		}

		return
	}

	// Acknowledge message only when handler succeeds
	if ackErr := msg.Ack(false); ackErr != nil {
		tracing.HandleError(span, ackErr)
		log.Warn().Err(ackErr).Str("routing_key", string(msg.RoutingKey)).Msg("Failed to Ack message")
	}
}

func (r *RabbitMQ) PublishMessage(ctx context.Context, exchange AmqpExchange, routingKey AmqpEvent, msg AmqpMessage) error {
	traceCtx, span := r.tracer.Start(ctx, "rabbitmq.publish",
		trace.WithAttributes(
			attribute.String("message.destination", string(exchange)),
			attribute.String("message.routing_key", string(routingKey)),
		),
	)
	defer span.End()

	jsonMsg, err := json.Marshal(msg)
	if err != nil {
		tracing.HandleError(span, err)
		return fmt.Errorf("failed to marshal AMQP payload")
	}
	payload := amqp.Publishing{
		ContentType:  "text/plain",
		Body:         jsonMsg,
		DeliveryMode: amqp.Persistent,
	}

	// Inject trace context into payload headers
	if payload.Headers == nil {
		payload.Headers = make(amqp.Table)
	}
	carrier := tracing.AmqpHeadersCarrier(payload.Headers)
	otel.GetTextMapPropagator().Inject(traceCtx, carrier)
	payload.Headers = amqp.Table(carrier)

	err = r.channel.PublishWithContext(traceCtx,
		string(exchange),   // exchange
		string(routingKey), // routing key
		false,              // mandatory
		false,              // immediate
		payload,
	)
	if err != nil {
		tracing.HandleError(span, err)

		log.Error().Err(err).
			Str("exchange", string(exchange)).
			Str("routing_key", string(routingKey)).
			Msg("AMQP event publish error")

		return fmt.Errorf("failed to publish AMQP message")
	}

	return nil
}

func (r *RabbitMQ) setupExchangesAndQueues() error {
	exchanges := []AmqpExchange{
		GatewayExchange,
		ServicesExchange,
		AnalyticsExchange,
		DeadLetterExchange,
	}

	for _, exchange := range exchanges {
		err := r.channel.ExchangeDeclare(
			string(exchange), // name
			"topic",          // type
			true,             // durable
			false,            // auto-deleted
			false,            // internal
			false,            // no-wait
			nil,              // arguments
		)
		if err != nil {
			return fmt.Errorf("failed to declare exchange: %s: %v", exchange, err)
		}
	}

	if err := r.declareAndBindQueue(
		GatewayQueue,
		[]AmqpEvent{"user.*"},
		GatewayExchange,
	); err != nil {
		return err
	}

	if err := r.declareAndBindQueue(
		DeadLetterQueue,
		[]AmqpEvent{"#"}, // Wildcard to catch all messages
		DeadLetterExchange,
	); err != nil {
		return err
	}

	if err := r.declareAndBindQueue(
		AssignDriverQueue,
		[]AmqpEvent{
			TripEventCreated,
			TripEventDriverNotInterested,
			TripEventDriverNotAvailable,
		},
		ServicesExchange,
	); err != nil {
		return err
	}

	if err := r.declareAndBindQueue(
		DriverUpdateQueue,
		[]AmqpEvent{DriverCmdDetailsUpdate},
		ServicesExchange,
	); err != nil {
		return err
	}

	if err := r.declareAndBindQueue(
		TripUpdateQueue,
		[]AmqpEvent{
			TripEventDriverAssigned,
			TripEventNoDriversFound,
			TripCmdStarted,
			DriverCmdEndTrip,
			TripCmdCancelled,
			TripCmdCompleted,
			TripCmdAborted,
			TripCmdRated,
		},
		ServicesExchange,
	); err != nil {
		return err
	}

	if err := r.declareAndBindQueue(
		PaymentQueue,
		[]AmqpEvent{
			PaymentEventWebhookReceived,
			PaymentEventCashReceived,
			PaymentCmdDriverPayout,
		},
		ServicesExchange,
	); err != nil {
		return err
	}

	if err := r.declareAndBindQueue(
		AnalyticsQueue,
		[]AmqpEvent{AnalyticsEventUpdate},
		AnalyticsExchange,
	); err != nil {
		return err
	}

	return nil
}

func (r *RabbitMQ) declareAndBindQueue(queueName AmqpQueue, messageTypes []AmqpEvent, exchange AmqpExchange) error {
	// Add configuration for dead letter queue
	var args amqp.Table
	if queueName != DeadLetterQueue {
		args = amqp.Table{"x-dead-letter-exchange": string(DeadLetterExchange)}
	}

	q, err := r.channel.QueueDeclare(
		string(queueName), // name
		true,              // durable
		false,             // delete when unused
		false,             // exclusive
		false,             // no-wait
		args,              // arguments with DLX config
	)
	if err != nil {
		return fmt.Errorf("failed to declare queue: %v", err)
	}

	for _, msg := range messageTypes {
		if err := r.channel.QueueBind(
			q.Name,           // queue name
			string(msg),      // routing key
			string(exchange), // exchange
			false,
			nil,
		); err != nil {
			return fmt.Errorf("failed to bind %s exchange to %s queue: %v", exchange, q.Name, err)
		}
	}

	return nil
}

func (r *RabbitMQ) Close() {
	if r.conn != nil {
		r.conn.Close()
	}

	if r.channel != nil {
		r.channel.Close()
	}
}
