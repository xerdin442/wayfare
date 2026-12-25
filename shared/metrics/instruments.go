package metrics

import (
	"go.opentelemetry.io/otel"
	metricapi "go.opentelemetry.io/otel/metric"
)

const meterName = "github.com/xerdin442/wayfare"

// NewCounter creates a counter. Like the other constructors here, it can be used in a
// package-level variable: recording starts once InitMetrics has run.
func NewCounter(name, description string) metricapi.Int64Counter {
	counter, err := GetMeter(meterName).Int64Counter(name, metricapi.WithDescription(description))
	if err != nil {
		otel.Handle(err)
	}
	return counter
}

// NewDuration creates a histogram of durations in seconds.
func NewDuration(name, description string) metricapi.Float64Histogram {
	histogram, err := GetMeter(meterName).Float64Histogram(name,
		metricapi.WithDescription(description),
		metricapi.WithUnit("s"),
		// The default buckets are sized for milliseconds
		metricapi.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60),
	)
	if err != nil {
		otel.Handle(err)
	}
	return histogram
}

// NewGauge creates a gauge whose values are read by observe on each scrape.
func NewGauge(name, description string, observe metricapi.Int64Callback) {
	if _, err := GetMeter(meterName).Int64ObservableGauge(name,
		metricapi.WithDescription(description),
		metricapi.WithInt64Callback(observe),
	); err != nil {
		otel.Handle(err)
	}
}
