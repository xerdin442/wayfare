package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/api/base"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/client"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/events"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/secrets"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/health"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/metrics"
	"github.com/xerdin442/wayfare/shared/storage"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/util"
	"golang.org/x/sync/errgroup"
)

type application struct {
	port   int
	config *base.Config
}

func main() {
	// Load environment variables
	env := secrets.Load()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	g, ctx := errgroup.WithContext(ctx)

	serviceName := "api-gateway"

	// Initialize tracer
	traceShutdown, err := tracing.InitTracer(ctx, &tracing.TraceConfig{
		ServiceName:       serviceName,
		Environment:       env.Environment,
		CollectorEndpoint: env.TraceCollectorEndpoint,
		Insecure:          env.Environment != "production",
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize tracer")
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		traceShutdown(shutdownCtx)
	}()

	// Initialize metrics
	metricsShutdown, err := metrics.InitMetrics(ctx, &metrics.MetricConfig{
		ServiceName: serviceName,
		Environment: env.Environment,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize metrics")
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		metricsShutdown(shutdownCtx)
	}()

	// Initialize analytics
	conn, err := analytics.SetupProvider(ctx, &analytics.AnalyticsConfig{
		ConnectionUri: env.ClickHouseUri,
		Username:      env.ClickHouseUsername,
		Password:      env.ClickHousePassword,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize analytics")
	}
	defer conn.Close()

	// Initialize logger
	zerolog.SetGlobalLevel(zerolog.InfoLevel)

	// Turn off debug messages in production
	if env.Environment == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	cache := storage.InitCache(ctx, env.RedisUri)

	rmq := messaging.NewRabbitMQ(env.AmqpUri)
	defer rmq.Close()

	grpcClients := client.NewRegistry(env.ServicePort, env.Environment, util.TLSConfig{
		CAFile: env.GrpcTLSCAFile,
	})
	defer grpcClients.Close()

	hub := ws.NewHub()
	hub.RegisterMetrics()

	baseCfg := &base.Config{
		Env:         env,
		Cache:       cache,
		Connections: hub,
		Clients:     grpcClients,
		Queue:       rmq,
		Uploader: &storage.FileUploadConfig{
			Folder:      "wayfare/uploads",
			CloudName:   env.CloudinaryName,
			ApiKey:      env.CloudinaryApiKey,
			CloudSecret: env.CloudinarySecret,
		},
		Tracer:     tracing.GetTracer(serviceName),
		HttpClient: tracing.NewHttpClient(),
	}

	gatewayHandler := events.NewGatewayEventsHandler(baseCfg)
	w1 := messaging.NewEventWorker(rmq, messaging.GatewayQueue)
	w1.RegisterHandler(gatewayHandler.HandleOutgoingWebsocketMessages, "user.*")

	analyticsHandler := analytics.NewAnalyticsEventHandler(conn)
	w2 := messaging.NewEventWorker(rmq, messaging.AnalyticsQueue)
	w2.RegisterHandler(analyticsHandler.HandleAnalyticsEvent, messaging.AnalyticsEventUpdate)

	app := &application{
		port:   env.GatewayPort,
		config: baseCfg,
	}

	g.Go(func() error {
		log.Info().Msg("Starting gateway event worker...")
		return w1.Start(ctx)
	})

	g.Go(func() error {
		log.Info().Msg("Starting websocket push subscriber...")
		return gatewayHandler.StartPushSubscriber(ctx)
	})

	g.Go(func() error {
		log.Info().Msg("Starting analytics event worker...")
		return w2.Start(ctx)
	})

	g.Go(func() error {
		log.Info().Msg("Starting metrics server...")
		// ClickHouse and the gRPC services are left out, because losing one of them only
		// affects part of the API
		return metrics.Serve(ctx, ":2112", health.Checks{
			"redis":    health.Redis(cache),
			"rabbitmq": rmq.Ping,
		})
	})

	g.Go(func() error {
		log.Info().Msg("Starting API gateway...")
		return app.serve(ctx)
	})

	if err := g.Wait(); err != nil {
		log.Fatal().Err(err).Msg("API Gateway stopped")
	}
}
