package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/shared/metrics"
	"github.com/xerdin442/wayfare/shared/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var jobRunsTotal = metrics.NewCounter("jobs.runs", "Scheduled job runs on this replica")

// errLockHeld means another replica has already claimed this run.
var errLockHeld = errors.New("job is already claimed by another replica")

// New creates a job scheduler that runs on Lagos time, whatever the host timezone.
func New() (gocron.Scheduler, error) {
	return gocron.NewScheduler(gocron.WithLocation(util.LagosLocation()))
}

// SingleRun names a job and makes each scheduled run execute on one replica only.
//
// The claim is kept for the whole of holdFor, even after the job finishes, so a
// replica whose clock is slightly behind can't run the job again. holdFor must be
// longer than any clock drift and shorter than the gap between two runs.
func SingleRun(cache *redis.Client, name string, holdFor time.Duration) []gocron.JobOption {
	return []gocron.JobOption{
		gocron.WithName(name),
		gocron.WithDistributedJobLocker(&redisLocker{cache: cache, holdFor: holdFor}),
		gocron.WithEventListeners(
			gocron.AfterLockError(func(_ uuid.UUID, jobName string, err error) {
				if errors.Is(err, errLockHeld) {
					log.Debug().Str("job", jobName).Msg("Skipping job claimed by another replica")
					return
				}
				recordRun(jobName, "lock_error")
				log.Error().Err(err).Str("job", jobName).Msg("Skipping job because its lock could not be checked")
			}),
			gocron.AfterJobRuns(func(_ uuid.UUID, jobName string) {
				recordRun(jobName, "success")
			}),
			gocron.AfterJobRunsWithError(func(_ uuid.UUID, jobName string, err error) {
				recordRun(jobName, "error")
				log.Error().Err(err).Str("job", jobName).Msg("Scheduled job failed")
			}),
		),
	}
}

func recordRun(jobName, outcome string) {
	jobRunsTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("job_name", jobName),
		attribute.String("outcome", outcome),
	))
}

type redisLocker struct {
	cache   *redis.Client
	holdFor time.Duration
}

// Lock fails when Redis is unreachable, so a job is skipped rather than risk
// running on every replica.
func (l *redisLocker) Lock(ctx context.Context, key string) (gocron.Lock, error) {
	lockKey, token := "lock:cron:"+key, uuid.NewString()

	claimed, err := l.cache.SetNX(ctx, lockKey, token, l.holdFor).Result()
	if err != nil {
		return nil, fmt.Errorf("failed to claim job lock: %w", err)
	}

	// The client resends a command whose reply was lost, so a refused claim may be
	// our own. Without this check the run would be skipped on every replica.
	if !claimed {
		holder, err := l.cache.Get(ctx, lockKey).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("failed to check job lock holder: %w", err)
		}
		if holder != token {
			return nil, errLockHeld
		}
	}

	return heldLock{}, nil
}

// heldLock expires on its own; see SingleRun.
type heldLock struct{}

func (heldLock) Unlock(context.Context) error { return nil }
