// Command run-job runs one of the driver service's scheduled jobs immediately, instead
// of waiting for its scheduled time. The end-to-end test uses it.
//
// It needs MONGO_URI and AMQP_URI:
//
//	go run ./services/driver/cmd/run-job <rollover|payouts>
package main

import (
	"context"
	"os"
	"time"

	"github.com/rs/zerolog/log"
	repo "github.com/xerdin442/wayfare/services/driver/internal/infra/repository"
	"github.com/xerdin442/wayfare/services/driver/internal/infra/tasks"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/storage"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal().Msg("Usage: run-job <rollover|payouts>")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	rmq := messaging.NewRabbitMQ(os.Getenv("AMQP_URI"))
	defer rmq.Close()

	database := storage.InitDatabase(ctx, os.Getenv("MONGO_URI"))
	h := tasks.NewDriverTasksHandler(repo.NewDriverRepository(database), rmq)

	var err error
	switch job := os.Args[1]; job {
	case "rollover":
		err = h.ResetDriverBalances(ctx)
	case "payouts":
		err = h.ProcessDriverPayouts(ctx)
	default:
		log.Fatal().Str("job", job).Msg("Unknown job")
	}
	if err != nil {
		log.Fatal().Err(err).Msg("Job failed")
	}
}
