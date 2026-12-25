package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/services/driver/internal/infra/events"
	repo "github.com/xerdin442/wayfare/services/driver/internal/infra/repository"
	"github.com/xerdin442/wayfare/services/driver/internal/infra/tasks"
	"github.com/xerdin442/wayfare/services/driver/internal/secrets"
	"github.com/xerdin442/wayfare/services/driver/internal/server"
	"github.com/xerdin442/wayfare/services/driver/internal/service"
	"github.com/xerdin442/wayfare/shared/health"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/metrics"
	"github.com/xerdin442/wayfare/shared/scheduler"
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
		ServiceName:       "driver-service",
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
		ServiceName: "driver-service",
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
	repo := repo.NewDriverRepository(database)
	svc := service.NewDriverService(repo)

	eventsHandler := events.NewDriverEventsHandler(repo, rmq, cache)
	tasksHandler := tasks.NewDriverTasksHandler(repo, rmq)

	// Initialize event workers and register event handlers
	w1 := messaging.NewEventWorker(rmq, messaging.AssignDriverQueue)
	w2 := messaging.NewEventWorker(rmq, messaging.DriverUpdateQueue)

	w1.RegisterHandler(
		eventsHandler.FindAndAssignDriver,
		messaging.TripEventCreated,
		messaging.TripEventDriverNotAvailable,
		messaging.TripEventDriverNotInterested,
	)
	w2.RegisterHandler(
		eventsHandler.HandleDriverUpdate,
		messaging.DriverCmdDetailsUpdate,
	)
	w2.RegisterHandler(
		eventsHandler.HandlePayoutReversal,
		messaging.DriverCmdPayoutReversed,
	)

	// Initialize job scheduler
	sh, err := scheduler.New()
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize job scheduler")
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		sh.ShutdownWithContext(shutdownCtx)
	}()

	// Register cron jobs. Times are in Lagos time, and each run executes on one replica
	_, err = sh.NewJob(
		gocron.DailyJob(
			1,
			gocron.NewAtTimes(
				gocron.NewAtTime(23, 59, 0),
			),
		),
		gocron.NewTask(func() error {
			return tasksHandler.ResetDriverBalances(ctx)
		}),
		scheduler.SingleRun(cache, "driver:balance_rollover", time.Hour)...,
	)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to register balance reset job")
	}

	_, err = sh.NewJob(
		gocron.DailyJob(
			1,
			gocron.NewAtTimes(
				gocron.NewAtTime(1, 0, 0),  // Initial attempt
				gocron.NewAtTime(4, 0, 0),  // First retry
				gocron.NewAtTime(12, 0, 0), // Second retry
			),
		),
		gocron.NewTask(func() error {
			return tasksHandler.ProcessDriverPayouts(ctx)
		}),
		scheduler.SingleRun(cache, "driver:payouts", time.Hour)...,
	)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to register driver payout job")
	}

	g.Go(func() error {
		log.Info().Msg("Starting event worker 1...")
		return w1.Start(ctx)
	})

	g.Go(func() error {
		log.Info().Msg("Starting event worker 2...")
		return w2.Start(ctx)
	})

	g.Go(func() error {
		log.Info().Msg("Starting job scheduler...")
		sh.Start()
		return nil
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
		log.Fatal().Err(err).Msg("Driver service stopped")
	}
}
