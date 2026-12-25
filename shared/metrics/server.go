package metrics

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/xerdin442/wayfare/shared/health"
)

// Serve exposes Prometheus metrics and health probes on addr. It shuts the server down when
// ctx is cancelled, which fails the probes during shutdown, so it doesn't keep the process alive during shutdown.
func Serve(ctx context.Context, addr string, checks health.Checks) error {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("GET /livez", health.Live)
	mux.HandleFunc("GET /readyz", checks.Ready)

	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(shutdownCtx)
	}()

	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
