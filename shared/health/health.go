package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.opentelemetry.io/otel/trace"
)

const checkTimeout = 3 * time.Second

// Check returns an error when a dependency can't be used.
type Check func(ctx context.Context) error

// Checks maps a dependency's name to its check.
type Checks map[string]Check

func Mongo(db *mongo.Database) Check {
	return func(ctx context.Context) error { return db.Client().Ping(ctx, nil) }
}

func Redis(cache *redis.Client) Check {
	return func(ctx context.Context) error { return cache.Ping(ctx).Err() }
}

// Live answers liveness probes. It checks no dependencies on purpose: a failed
// liveness probe restarts the service, which can't fix a database that is down.
func Live(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

type response struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks"`
}

// Ready answers readiness probes with 200 when every check passes, and 503 otherwise.
// Failure details are only logged, because they can include connection addresses.
func (c Checks) Ready(w http.ResponseWriter, r *http.Request) {
	failures := c.run(untraced(r.Context()))

	res, code := response{Status: "ok", Checks: make(map[string]string, len(c))}, http.StatusOK
	for name := range c {
		res.Checks[name] = "ok"
	}
	for name, err := range failures {
		res.Status, res.Checks[name], code = "unavailable", "unavailable", http.StatusServiceUnavailable
		log.Warn().Err(err).Str("dependency", name).Msg("Readiness check failed")
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(res)
}

// run executes the checks in parallel and returns the errors of those that failed.
func (c Checks) run(ctx context.Context) map[string]error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		failures = make(map[string]error)
	)
	for name, check := range c {
		wg.Go(func() {
			// The buffer lets a check that ignores the timeout finish without blocking
			result := make(chan error, 1)
			go func() { result <- check(ctx) }()

			var err error
			select {
			case err = <-result:
			case <-ctx.Done():
				err = ctx.Err()
			}
			if err != nil {
				mu.Lock()
				failures[name] = err
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	return failures
}

// untraced marks the context as unsampled, so frequent probes don't fill the trace
// store with database pings.
func untraced(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{1},
	}))
}
