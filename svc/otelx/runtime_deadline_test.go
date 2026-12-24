package otelx

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const slowExportTimeout = 10 * time.Second

func TestShutdownEndsAtCallerDeadlineWhenExportersHang(t *testing.T) {
	for _, timeout := range []time.Duration{0, 2 * time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				spans := &slowSpanExporter{
					delay: time.Hour,
				}
				metrics := &slowMetricExporter{
					delay: time.Hour,
				}
				r := openSlowRuntime(t, spans, metrics)
				recordTelemetry(t, r, sdktrace.DefaultMaxQueueSize)

				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				started := time.Now()
				err := r.Shutdown(ctx)
				if elapsed := time.Since(started); elapsed != timeout {
					t.Errorf("shutdown took %v, want the %v given by the caller", elapsed, timeout)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("shutdown must report the exceeded deadline, got: %v", err)
				}
				if spans.shutdowns.Load() != 1 || metrics.shutdowns.Load() != 1 {
					t.Errorf(
						"exporter shutdowns: traces=%d metrics=%d, want 1 each",
						spans.shutdowns.Load(),
						metrics.shutdowns.Load(),
					)
				}
			})
		})
	}
}

func TestShutdownExportsMetricsWhenTraceExporterHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		metrics := &slowMetricExporter{}
		r := openSlowRuntime(
			t,
			&slowSpanExporter{
				delay: time.Hour,
			},
			metrics,
		)
		recordTelemetry(t, r, 1)

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := r.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("shutdown must report the exceeded deadline, got: %v", err)
		}
		if metrics.exported.Load() == 0 {
			t.Error("a hung trace exporter used up the time for metrics")
		}
	})
}

func TestShutdownDeliversEverythingToSlowExporters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const spanCount = 2*sdktrace.DefaultMaxExportBatchSize + 1
		spans := &slowSpanExporter{
			delay: 3 * time.Second,
		}
		metrics := &slowMetricExporter{
			delay: 3 * time.Second,
		}
		r := openSlowRuntime(t, spans, metrics)
		recordTelemetry(t, r, spanCount)
		// Stop while a span batch and a periodic metric export are in progress.
		time.Sleep(5500 * time.Millisecond)

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := r.Shutdown(ctx); err != nil {
			t.Errorf("shutdown with working exporters: %v", err)
		}
		if got := spans.exported.Load(); got != spanCount {
			t.Errorf("exported spans: got %d, want %d", got, spanCount)
		}
		if metrics.exported.Load() == 0 {
			t.Error("metrics were not exported")
		}
	})
}

func openSlowRuntime(t *testing.T, spans sdktrace.SpanExporter, metrics sdkmetric.Exporter) *Runtime {
	t.Helper()
	r, err := Open(
		t.Context(),
		RuntimeConfig{
			Enabled:  true,
			Resource: resource.Empty(),
			NewSpanExporter: func(context.Context) (sdktrace.SpanExporter, error) {
				return spans, nil
			},
			NewMetricExporter: func(context.Context) (sdkmetric.Exporter, error) {
				return metrics, nil
			},
			BatchOptions: []sdktrace.BatchSpanProcessorOption{
				sdktrace.WithBatchTimeout(5 * time.Second),
				sdktrace.WithExportTimeout(slowExportTimeout),
			},
			ReaderOptions: []sdkmetric.PeriodicReaderOption{
				sdkmetric.WithInterval(5 * time.Second),
				sdkmetric.WithTimeout(slowExportTimeout),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func recordTelemetry(t *testing.T, r *Runtime, spanCount int) {
	t.Helper()
	tracer := r.TracerProvider.Tracer("test")
	for range spanCount {
		_, span := tracer.Start(t.Context(), "operation")
		span.End()
	}
	counter, err := r.MeterProvider.Meter("test").Int64Counter("test.requests")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(t.Context(), 1)
}

type slowSpanExporter struct {
	delay     time.Duration
	exported  atomic.Int64
	shutdowns atomic.Int64
}

func (e *slowSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if err := waitForCollector(ctx, e.delay); err != nil {
		return err
	}
	e.exported.Add(int64(len(spans)))
	return nil
}

func (e *slowSpanExporter) Shutdown(context.Context) error {
	e.shutdowns.Add(1)
	return nil
}

type slowMetricExporter struct {
	failingMetricExporter
	delay     time.Duration
	exported  atomic.Int64
	shutdowns atomic.Int64
}

func (e *slowMetricExporter) Export(ctx context.Context, _ *metricdata.ResourceMetrics) error {
	if err := waitForCollector(ctx, e.delay); err != nil {
		return err
	}
	e.exported.Add(1)
	return nil
}

func (e *slowMetricExporter) Shutdown(context.Context) error {
	e.shutdowns.Add(1)
	return nil
}

func waitForCollector(ctx context.Context, delay time.Duration) error {
	select {
	case <-time.After(delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
