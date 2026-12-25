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
	"github.com/xerdin442/wayfare/services/trip/internal/infra/events"
	repo "github.com/xerdin442/wayfare/services/trip/internal/infra/repository"
	"github.com/xerdin442/wayfare/services/trip/internal/infra/tasks"
	"github.com/xerdin442/wayfare/services/trip/internal/secrets"
	"github.com/xerdin442/wayfare/services/trip/internal/server"
	"github.com/xerdin442/wayfare/services/trip/internal/service"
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
		ServiceName:       "trip-service",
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
		ServiceName: "trip-service",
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

	repo := repo.NewTripRepository(database)
	svc := service.NewTripService(repo, rmq, cache, env)

	eventsHandler := events.NewTripEventsHandler(repo, rmq)
	tasksHandler := tasks.NewTripTasksHandler(repo, rmq)

	w := messaging.NewEventWorker(rmq, messaging.TripUpdateQueue)
	w.RegisterHandler(
		eventsHandler.HandleTripUpdate,
		messaging.TripEventDriverAssigned,
		messaging.TripEventNoDriversFound,
		messaging.DriverCmdEndTrip,
		messaging.TripCmdStarted,
		messaging.TripCmdCancelled,
		messaging.TripCmdCompleted,
		messaging.TripCmdAborted,
		messaging.TripCmdRated,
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
			return tasksHandler.HandleDriverUpdate(ctx)
		}),
		scheduler.SingleRun(cache, "trip:driver_ratings", time.Hour)...,
	)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to register driver update job")
	}

	// Abort trips that have been searching for too long
	_, err = sh.NewJob(
		gocron.DurationJob(time.Minute),
		gocron.NewTask(func() error {
			return tasksHandler.AbortStaleTrips(ctx)
		}),
		scheduler.SingleRun(cache, "trip:abort_stale", 50*time.Second)...,
	)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to register stale trip job")
	}

	g.Go(func() error {
		log.Info().Msg("Starting event worker...")
		return w.Start(ctx)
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
		log.Fatal().Err(err).Msg("Trip service stopped")
	}
}
