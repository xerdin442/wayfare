package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/shared/retry"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/util"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	// publishConfirmTimeout bounds how long a publish waits for the broker's confirm.
	publishConfirmTimeout = 10 * time.Second

	// Consumer resubscription backoff after the connection or channel drops.
	consumeRetryInitialWait = 1 * time.Second
	consumeRetryMaxWait     = 30 * time.Second
)

// RabbitMQ shares one connection, redialled when it drops. Publishes go through a
// dedicated confirm-mode channel, and each consumer opens its own channel, so a
// channel-level error in one doesn't stop the others.
type RabbitMQ struct {
	uri    string
	tracer trace.Tracer

	mu      sync.Mutex
	conn    *amqp.Connection
	pubCh   *amqp.Channel
	closing bool
}

func NewRabbitMQ(uri string) *RabbitMQ {
	if _, err := amqp.ParseURI(uri); err != nil {
		log.Fatal().Err(err).Msg("Invalid AMQP connection URI")
	}

	rmq := &RabbitMQ{
		uri:    uri,
		tracer: tracing.GetTracer("rabbitmq"),
	}

	var connErr error
	for range 20 {
		if _, connErr = rmq.connection(); connErr == nil {
			break
		}

		log.Warn().Err(connErr).Msg("Waiting for RabbitMQ...")
		time.Sleep(10 * time.Second)
	}

	if connErr != nil {
		log.Fatal().Err(connErr).Msg("Failed to connect to RabbitMQ")
	}

	return rmq
}

// connection returns the live connection, dialling a new one (and redeclaring the
// topology) if the previous one has closed. It makes a single attempt: callers own
// the retry policy, so the lock is never held across a backoff.
func (r *RabbitMQ) connection() (*amqp.Connection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closing {
		return nil, util.ErrBusClosed
	}
	if r.conn != nil && !r.conn.IsClosed() {
		return r.conn, nil
	}

	conn, err := amqp.Dial(r.uri)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}

	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to open setup channel: %w", err)
	}
	defer ch.Close()

	if err := setupExchangesAndQueues(ch); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to setup exchanges and queues: %w", err)
	}

	if r.conn != nil {
		log.Info().Msg("Reconnected to RabbitMQ")
	}
	r.conn = conn
	r.pubCh = nil

	return conn, nil
}

// Ping reports whether the connection is open. Consumers and publishers redial a
// dropped connection, so it only reads the state.
func (r *RabbitMQ) Ping(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closing {
		return util.ErrBusClosed
	}
	if r.conn == nil || r.conn.IsClosed() {
		return errors.New("RabbitMQ connection is closed")
	}

	return nil
}

// publishChannel returns the publishing channel in confirm-mode,
// reopening it after a channel or connection failure.
func (r *RabbitMQ) publishChannel() (*amqp.Channel, error) {
	conn, err := r.connection()
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closing {
		return nil, util.ErrBusClosed
	}
	if r.pubCh != nil && !r.pubCh.IsClosed() {
		return r.pubCh, nil
	}

	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("failed to open publishing channel: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		ch.Close()
		return nil, fmt.Errorf("failed to enable publisher confirms: %w", err)
	}

	r.pubCh = ch
	return ch, nil
}

// ConsumeMessages consumes queueName until ctx is cancelled. If the connection or
// channel drops, it resubscribes with backoff instead of returning, so a broker
// restart doesn't leave the service running without consumers.
func (r *RabbitMQ) ConsumeMessages(ctx context.Context, queueName AmqpQueue, handler func(context.Context, amqp.Delivery) error) error {
	wait := consumeRetryInitialWait

	for {
		subscribed, err := r.consumeOnce(ctx, queueName, handler)
		if ctx.Err() != nil {
			return nil
		}
		if subscribed {
			wait = consumeRetryInitialWait
		}

		log.Warn().Err(err).Dur("retry_in", wait).Msgf("Consumer for %s queue stopped. Resubscribing...", queueName)

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}

		wait = min(wait*2, consumeRetryMaxWait)
	}
}

// consumeOnce runs one subscription on its own channel. subscribed reports whether
// the subscription started, which resets the caller's backoff.
func (r *RabbitMQ) consumeOnce(ctx context.Context, queueName AmqpQueue, handler func(context.Context, amqp.Delivery) error) (subscribed bool, err error) {
	conn, err := r.connection()
	if err != nil {
		return false, err
	}

	ch, err := conn.Channel()
	if err != nil {
		return false, fmt.Errorf("failed to open channel for %s queue: %w", queueName, err)
	}
	defer ch.Close()

	// Ensure fair dispatch
	if err := ch.Qos(
		1,     // prefetchCount
		0,     // prefetchSize
		false, // global
	); err != nil {
		return false, fmt.Errorf("failed to set QoS for %s queue: %w", queueName, err)
	}

	msgs, err := ch.Consume(
		string(queueName), // queue
		"",                // consumer
		false,             // auto-ack
		false,             // exclusive
		false,             // no-local
		false,             // no-wait
		nil,               // args
	)
	if err != nil {
		return false, fmt.Errorf("failed to consume from %s queue: %w", queueName, err)
	}

	// Process one message at a time. Cancelling the context stops the loop after
	// the in-flight message, so handlers finish before the worker returns.
	for {
		select {
		case <-ctx.Done():
			return true, nil
		case msg, ok := <-msgs:
			if !ok {
				return true, util.ErrChannelClosed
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

	start, outcome := time.Now(), outcomeSuccess
	defer func() { recordConsumed(ctx, queueName, msg.Exchange, msg.RoutingKey, outcome, start) }()

	attempts := 0
	retryErr := retry.WithBackoff(ctx, retry.DefaultConfig(), func() error {
		attempts++
		return handler(ctx, msg)
	})

	if retryErr == nil {
		// Acknowledge message only when handler succeeds
		if ackErr := msg.Ack(false); ackErr != nil {
			tracing.HandleError(span, ackErr)
			log.Warn().Err(ackErr).Str("routing_key", msg.RoutingKey).Msg("Failed to Ack message")
		}
		return
	}

	tracing.HandleError(span, retryErr)
	log.Warn().Err(retryErr).
		Str("routing_key", msg.RoutingKey).
		Int("attempts", attempts).
		Bool("permanent", retry.IsPermanent(retryErr)).
		Msgf("Failed to consume message from %s queue", queueName)

	// Publish to the DLX ourselves so the failure details travel with the message,
	// then Ack the original. Rejecting would dead-letter it without these headers.
	dlxErr := r.deadLetter(ctx, queueName, msg, retryErr, attempts)
	if dlxErr == nil {
		outcome = outcomeDeadLettered
		if ackErr := msg.Ack(false); ackErr != nil {
			tracing.HandleError(span, ackErr)
			log.Warn().Err(ackErr).Str("routing_key", msg.RoutingKey).Msg("Failed to Ack dead-lettered message")
		}
		return
	}

	tracing.HandleError(span, dlxErr)
	log.Warn().Err(dlxErr).Str("routing_key", msg.RoutingKey).Msg("Failed to publish to DLX; rejecting instead")

	outcome = outcomeRejected

	// Fall back to the queue's broker-side dead-lettering, without failure details
	if err := msg.Reject(false); err != nil {
		tracing.HandleError(span, err)
		log.Warn().Err(err).Str("routing_key", msg.RoutingKey).Msg("Failed to send message to DLQ")
	}
}

// deadLetterHeaders copies the delivery's headers and adds the failure details.
func deadLetterHeaders(queueName AmqpQueue, msg amqp.Delivery, cause error, attempts int) amqp.Table {
	headers := make(amqp.Table, len(msg.Headers)+6)
	maps.Copy(headers, msg.Headers)

	headers["x-death-reason"] = cause.Error()
	headers["x-origin-exchange"] = msg.Exchange
	headers["x-origin-routing-key"] = msg.RoutingKey
	headers["x-origin-queue"] = string(queueName)
	headers["x-retry-count"] = int32(attempts)
	headers["x-permanent-failure"] = retry.IsPermanent(cause)
	headers["x-failed-at"] = time.Now().UTC().Format(time.RFC3339)

	return headers
}

func (r *RabbitMQ) deadLetter(ctx context.Context, queueName AmqpQueue, msg amqp.Delivery, cause error, attempts int) error {
	contentType := msg.ContentType
	if contentType == "" {
		contentType = "application/json"
	}

	return r.publish(ctx, DeadLetterExchange, msg.RoutingKey, amqp.Publishing{
		ContentType:  contentType,
		Body:         msg.Body,
		DeliveryMode: amqp.Persistent,
		Headers:      deadLetterHeaders(queueName, msg, cause, attempts),
	})
}

// publish sends one message and waits for the broker to confirm it.
func (r *RabbitMQ) publish(ctx context.Context, exchange AmqpExchange, routingKey string, payload amqp.Publishing) error {
	ch, err := r.publishChannel()
	if err != nil {
		return err
	}

	confirmation, err := ch.PublishWithDeferredConfirmWithContext(ctx,
		string(exchange), // exchange
		routingKey,       // routing key
		false,            // mandatory
		false,            // immediate
		payload,
	)
	if err != nil {
		return err
	}

	waitCtx, cancel := context.WithTimeout(ctx, publishConfirmTimeout)
	defer cancel()

	acked, err := confirmation.WaitContext(waitCtx)
	if err != nil {
		return fmt.Errorf("no publisher confirm: %w", err)
	}
	if !acked {
		// A nack, or the channel closed before the broker confirmed
		return errors.New("broker did not confirm the publish")
	}

	return nil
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

	// Inject trace context into payload headers
	carrier := tracing.AmqpHeadersCarrier(make(amqp.Table))
	otel.GetTextMapPropagator().Inject(traceCtx, carrier)

	err = r.publish(traceCtx, exchange, string(routingKey), amqp.Publishing{
		ContentType:  "application/json",
		Body:         jsonMsg,
		DeliveryMode: amqp.Persistent,
		Headers:      amqp.Table(carrier),
	})
	recordPublished(ctx, exchange, routingKey, err)
	if err != nil {
		tracing.HandleError(span, err)

		log.Error().Err(err).
			Str("exchange", string(exchange)).
			Str("routing_key", string(routingKey)).
			Msg("AMQP event publish error")

		return fmt.Errorf("failed to publish AMQP message: %w", err)
	}

	return nil
}

func setupExchangesAndQueues(ch *amqp.Channel) error {
	exchanges := []AmqpExchange{
		GatewayExchange,
		ServicesExchange,
		AnalyticsExchange,
		DeadLetterExchange,
	}

	for _, exchange := range exchanges {
		err := ch.ExchangeDeclare(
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

	bindings := []struct {
		queue    AmqpQueue
		events   []AmqpEvent
		exchange AmqpExchange
	}{
		{GatewayQueue, []AmqpEvent{"user.*"}, GatewayExchange},
		{DeadLetterQueue, []AmqpEvent{"#"}, DeadLetterExchange}, // Wildcard to catch all messages
		{AssignDriverQueue, []AmqpEvent{
			TripEventCreated,
			TripEventDriverNotInterested,
			TripEventDriverNotAvailable,
		}, ServicesExchange},
		{DriverUpdateQueue, []AmqpEvent{DriverCmdDetailsUpdate, DriverCmdPayoutReversed}, ServicesExchange},
		{TripUpdateQueue, []AmqpEvent{
			TripEventDriverAssigned,
			TripEventNoDriversFound,
			TripCmdStarted,
			DriverCmdEndTrip,
			TripCmdCancelled,
			TripCmdCompleted,
			TripCmdAborted,
			TripCmdRated,
		}, ServicesExchange},
		{PaymentQueue, []AmqpEvent{
			PaymentEventWebhookReceived,
			PaymentEventCashReceived,
			PaymentCmdDriverPayout,
		}, ServicesExchange},
		{AnalyticsQueue, []AmqpEvent{AnalyticsEventUpdate}, AnalyticsExchange},
	}

	for _, b := range bindings {
		if err := declareAndBindQueue(ch, b.queue, b.events, b.exchange); err != nil {
			return err
		}
	}

	return nil
}

func declareAndBindQueue(ch *amqp.Channel, queueName AmqpQueue, messageTypes []AmqpEvent, exchange AmqpExchange) error {
	// Add configuration for dead letter queue
	var args amqp.Table
	if queueName != DeadLetterQueue {
		args = amqp.Table{"x-dead-letter-exchange": string(DeadLetterExchange)}
	}

	q, err := ch.QueueDeclare(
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
		if err := ch.QueueBind(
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

// Close closes the publishing channel before the connection, and stops any
// further reconnects. Consumer channels close with the connection.
func (r *RabbitMQ) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closing = true

	if r.pubCh != nil {
		r.pubCh.Close()
		r.pubCh = nil
	}

	if r.conn != nil {
		r.conn.Close()
		r.conn = nil
	}
}
