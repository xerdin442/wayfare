package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	repo "github.com/xerdin442/wayfare/services/rider/internal/repository"
	"github.com/xerdin442/wayfare/services/rider/internal/secrets"
	"github.com/xerdin442/wayfare/services/rider/internal/server"
	"github.com/xerdin442/wayfare/services/rider/internal/service"
	"github.com/xerdin442/wayfare/shared/health"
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
		ServiceName:       "rider-service",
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
		ServiceName: "rider-service",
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

	// Initialize database
	database := storage.InitDatabase(ctx, env.MongoUri)

	// Setup repository and service
	repo := repo.NewRiderRepository(database)
	svc := service.NewRiderService(repo)

	g.Go(func() error {
		log.Info().Msg("Starting metrics server...")
		return metrics.Serve(ctx, ":2112", health.Checks{
			"mongodb": health.Mongo(database),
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
		log.Fatal().Err(err).Msg("Rider service stopped")
	}
}
