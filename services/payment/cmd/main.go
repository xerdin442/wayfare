package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/services/payment/internal/infra/events"
	repo "github.com/xerdin442/wayfare/services/payment/internal/infra/repository"
	"github.com/xerdin442/wayfare/services/payment/internal/secrets"
	"github.com/xerdin442/wayfare/services/payment/internal/server"
	"github.com/xerdin442/wayfare/services/payment/internal/service"
	"github.com/xerdin442/wayfare/shared/health"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/metrics"
	"github.com/xerdin442/wayfare/shared/storage"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/util"
	"golang.org/x/sync/errgroup"
)

func main() {
	// Load environment variables
	env := secrets.Load()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	g, ctx := errgroup.WithContext(ctx)

	// Initialize tracer
	tracerCfg := &tracing.TraceConfig{
		ServiceName:       "payment-service",
		Environment:       env.Environment,
		CollectorEndpoint: env.TraceCollectorEndpoint,
		Insecure:          env.Environment != "production",
	}
	traceShutdown, err := tracing.InitTracer(ctx, tracerCfg)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize tracer")
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		traceShutdown(shutdownCtx)
	}()

	// Initialize metrics
	metricsCfg := &metrics.MetricConfig{
		ServiceName: "payment-service",
		Environment: env.Environment,
	}
	metricsShutdown, err := metrics.InitMetrics(ctx, metricsCfg)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize metrics")
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		metricsShutdown(shutdownCtx)
	}()

	// Initialize logger
	zerolog.SetGlobalLevel(zerolog.InfoLevel)

	database := storage.InitDatabase(ctx, env.MongoUri)
	cache := storage.InitCache(ctx, env.RedisUri)

	rmq := messaging.NewRabbitMQ(env.AmqpUri)
	defer rmq.Close()

	// Setup repository and service
	repo := repo.NewPaymentRepository(database)
	svc := service.NewPaymentService(repo, rmq, cache, env)
	h := events.NewPaymentEventsHandler(repo, rmq, cache, env)

	w := messaging.NewEventWorker(rmq, messaging.PaymentQueue)
	w.RegisterHandler(h.HandleWebhook, messaging.PaymentEventWebhookReceived)
	w.RegisterHandler(h.HandleCashPayment, messaging.PaymentEventCashReceived)
	w.RegisterHandler(h.HandleDriverPayout, messaging.PaymentCmdDriverPayout)

	g.Go(func() error {
		log.Info().Msg("Starting event worker...")
		return w.Start(ctx)
	})

	g.Go(func() error {
		log.Info().Msg("Starting metrics server...")
		return metrics.Serve(ctx, ":2112", health.Checks{
			"mongodb":  health.Mongo(database),
			"redis":    health.Redis(cache),
			"rabbitmq": rmq.Ping,
		})
	})

	tlsOpts, err := util.ServerOptions(env.Environment, util.TLSConfig{
		CertFile: env.GrpcTLSCertFile,
		KeyFile:  env.GrpcTLSKeyFile,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to configure gRPC TLS")
	}

	srv := server.New(tlsOpts...)

	g.Go(func() error {
		return srv.Start(ctx, svc, env.ServicePort)
	})

	if err := g.Wait(); err != nil {
		log.Fatal().Err(err).Msg("Payment service stopped")
	}
}
