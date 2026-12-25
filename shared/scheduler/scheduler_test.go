package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-co-op/gocron/v2"
	"github.com/redis/go-redis/v9"
)

func newTestCache(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	cache := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = cache.Close() })

	return cache, mr
}

// runOnReplicas fires the same job once on each of n schedulers and returns how
// many of them executed it.
func runOnReplicas(t *testing.T, cache *redis.Client, n int) int32 {
	t.Helper()

	var runs atomic.Int32
	for range n {
		sh, err := New()
		if err != nil {
			t.Fatalf("failed to create scheduler: %v", err)
		}

		if _, err := sh.NewJob(
			gocron.OneTimeJob(gocron.OneTimeJobStartImmediately()),
			gocron.NewTask(func() { runs.Add(1) }),
			SingleRun(cache, "test:job", time.Hour)...,
		); err != nil {
			t.Fatalf("failed to register job: %v", err)
		}

		sh.Start()
		time.Sleep(50 * time.Millisecond)
		if err := sh.Shutdown(); err != nil {
			t.Fatalf("failed to shut down scheduler: %v", err)
		}
	}

	return runs.Load()
}

func TestSingleRunExecutesOnOneReplica(t *testing.T) {
	cache, mr := newTestCache(t)

	// Replicas fire one after another, so this also covers a late replica
	// arriving after the first run has finished.
	if got := runOnReplicas(t, cache, 3); got != 1 {
		t.Fatalf("expected 1 run across replicas, got %d", got)
	}

	mr.FastForward(time.Hour)
	if got := runOnReplicas(t, cache, 3); got != 1 {
		t.Fatalf("expected the next scheduled run to execute once, got %d", got)
	}
}

func TestSingleRunSkipsJobWhenRedisIsDown(t *testing.T) {
	cache, mr := newTestCache(t)
	mr.Close()

	if got := runOnReplicas(t, cache, 1); got != 0 {
		t.Fatalf("expected no runs without a lock, got %d", got)
	}
}

func TestLockIsSeparatePerJob(t *testing.T) {
	cache, _ := newTestCache(t)
	locker := &redisLocker{cache: cache, holdFor: time.Minute}

	if _, err := locker.Lock(t.Context(), "a"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := locker.Lock(t.Context(), "b"); err != nil {
		t.Fatalf("expected another job to be unaffected, got %v", err)
	}
	if _, err := locker.Lock(t.Context(), "a"); !errors.Is(err, errLockHeld) {
		t.Fatalf("expected errLockHeld, got %v", err)
	}
}

// lostReplyHook sends each SETNX twice, as the client does when the first reply is lost.
type lostReplyHook struct{}

func (lostReplyHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (lostReplyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (lostReplyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if _, ok := cmd.(*redis.BoolCmd); ok {
			_ = next(ctx, cmd)
		}
		return next(ctx, cmd)
	}
}

func TestLockSurvivesLostReply(t *testing.T) {
	cache, _ := newTestCache(t)
	cache.AddHook(lostReplyHook{})
	locker := &redisLocker{cache: cache, holdFor: time.Minute}

	if _, err := locker.Lock(t.Context(), "a"); err != nil {
		t.Fatalf("expected the resent claim to be recognised, got %v", err)
	}
	if _, err := locker.Lock(t.Context(), "a"); !errors.Is(err, errLockHeld) {
		t.Fatalf("expected errLockHeld for another claim, got %v", err)
	}
}

func TestNewSchedulesInLagosTime(t *testing.T) {
	sh, err := New()
	if err != nil {
		t.Fatalf("failed to create scheduler: %v", err)
	}
	defer sh.Shutdown()

	job, err := sh.NewJob(
		gocron.DailyJob(1, gocron.NewAtTimes(gocron.NewAtTime(23, 59, 0))),
		gocron.NewTask(func() {}),
	)
	if err != nil {
		t.Fatalf("failed to register job: %v", err)
	}
	sh.Start()

	next, err := job.NextRun()
	if err != nil {
		t.Fatalf("failed to get next run: %v", err)
	}
	if got := next.UTC().Format("15:04"); got != "22:59" {
		t.Fatalf("expected 23:59 in Lagos to be 22:59 UTC, got %s", got)
	}
}
