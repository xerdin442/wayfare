package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func probe(t *testing.T, c Checks) (int, response, string) {
	t.Helper()

	w := httptest.NewRecorder()
	c.Ready(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	body := w.Body.String()
	var res response
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("invalid response %q: %v", body, err)
	}
	return w.Code, res, body
}

func passing(context.Context) error { return nil }

func TestReadyWhenAllChecksPass(t *testing.T) {
	code, res, _ := probe(t, Checks{"mongodb": passing, "redis": passing})
	if code != http.StatusOK || res.Status != "ok" || res.Checks["mongodb"] != "ok" || res.Checks["redis"] != "ok" {
		t.Fatalf("expected a ready response, got %d %+v", code, res)
	}
}

func TestReadyReportsFailedDependencyWithoutDetails(t *testing.T) {
	code, res, body := probe(t, Checks{
		"mongodb": passing,
		"redis":   func(context.Context) error { return errors.New("dial tcp 10.0.0.5:6379: refused") },
	})
	if code != http.StatusServiceUnavailable || res.Checks["redis"] != "unavailable" || res.Checks["mongodb"] != "ok" {
		t.Fatalf("expected only redis to be unavailable, got %d %+v", code, res)
	}
	if strings.Contains(body, "10.0.0.5") {
		t.Fatalf("response exposes the failure details: %s", body)
	}
}

func TestReadyTimesOutAStuckCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)

		code, res, _ := probe(t, Checks{"rabbitmq": func(context.Context) error {
			<-release
			return nil
		}})
		if code != http.StatusServiceUnavailable || res.Checks["rabbitmq"] != "unavailable" {
			t.Fatalf("expected the stuck check to fail, got %d %+v", code, res)
		}
	})
}

func TestReadyDoesNotTraceChecks(t *testing.T) {
	tracer := sdktrace.NewTracerProvider().Tracer("test")

	probe(t, Checks{"mongodb": func(ctx context.Context) error {
		_, span := tracer.Start(ctx, "ping")
		defer span.End()
		if span.SpanContext().IsSampled() {
			t.Error("expected the ping not to be sampled")
		}
		return nil
	}})
}
