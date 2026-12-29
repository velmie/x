// Package otelx assembles OpenTelemetry providers and owns their lifecycle.
// SetupService provides a standard service profile without installing globals.
// Open supports native exporter and resource customization.
package otelx

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// ErrInvalidConfig identifies an invalid runtime or propagation configuration.
var ErrInvalidConfig = errors.New("invalid telemetry configuration")

// RuntimeConfig selects providers, propagation, and native SDK configuration.
// Its zero value disables telemetry. Successful factories transfer exporter
// ownership to Open.
type RuntimeConfig struct {
	// Enabled permits resource acquisition; false returns no-op providers.
	Enabled bool
	// Resource is the explicit resource shared by enabled providers and is required when Enabled is true.
	Resource *resource.Resource
	// Propagator defaults to bounded W3C propagation without baggage.
	Propagator propagation.TextMapPropagator
	// NewSpanExporter optionally constructs a trace exporter. On success it must
	// return a non-nil exporter and transfer ownership to Open. On error the
	// factory releases what it acquired, and Open ignores the exporter result.
	NewSpanExporter func(ctx context.Context) (sdktrace.SpanExporter, error)
	// NewMetricExporter optionally constructs a metric exporter. On success it
	// must return a non-nil exporter and transfer ownership to Open. On error
	// the factory releases what it acquired, and Open ignores the exporter result.
	NewMetricExporter func(ctx context.Context) (sdkmetric.Exporter, error)
	// PrometheusRegistry selects scraping instead of a periodic metric exporter.
	// The registry must be dedicated to this runtime.
	PrometheusRegistry *prometheus.Registry
	// Sampler defaults to parent-based sampling of all root traces.
	Sampler sdktrace.Sampler
	// Views configure metric streams using native SDK views.
	Views []sdkmetric.View
	// BatchOptions configure the native batch span processor.
	BatchOptions []sdktrace.BatchSpanProcessorOption
	// ReaderOptions configure the native periodic metric reader.
	ReaderOptions []sdkmetric.PeriodicReaderOption
	// FlushTimeout has no effect.
	//
	// Deprecated: The context passed to Shutdown bounds the whole stop.
	FlushTimeout time.Duration
}

// Runtime owns providers and exposes their native instrumentation interfaces.
// Stop all producers and the scrape server before Shutdown. Do not shut down
// the exposed providers independently.
type Runtime struct {
	// TracerProvider supplies tracers for application instrumentation.
	TracerProvider trace.TracerProvider
	// MeterProvider supplies meters for application instrumentation.
	MeterProvider metric.MeterProvider
	// Propagator carries the selected boundary policy.
	Propagator propagation.TextMapPropagator
	// PrometheusHandler serves a dedicated registry when Prometheus was selected.
	PrometheusHandler http.Handler

	traces       *sdktrace.TracerProvider
	metrics      *sdkmetric.MeterProvider
	traceExport  *shutdownSpanExporter
	metricExport *shutdownMetricExporter
	exports      context.Context // Ends when the context of Shutdown does.
	stopExports  context.CancelFunc
	shutdownOnce sync.Once
	shutdownErr  error
	output       *os.File
	transport    *http.Transport
}

// Open constructs the selected pipelines and cleans up partial initialization.
// It does not set globals or select an exporter. Enabled runtimes require a
// resource and at least one pipeline. Metric export and Prometheus are mutually
// exclusive. Exporter errors and cleanup failures remain available to errors.Is
// and errors.As. Exporters own native workers; callers retain ownership of
// borrowed files and transports and close them after Shutdown.
//
// The SDK merges OTEL_RESOURCE_ATTRIBUTES and OTEL_SERVICE_NAME into the
// explicit resource, with explicit attributes taking precedence. Native
// exporters may read other OTEL_* settings. Services requiring strict identity
// must validate their environment before calling Open.
func Open(ctx context.Context, cfg RuntimeConfig) (*Runtime, error) {
	propagator := cfg.Propagator
	if propagator == nil {
		propagator = newDefaultPropagation()
	}
	r := &Runtime{
		TracerProvider: tracenoop.NewTracerProvider(),
		MeterProvider:  metricnoop.NewMeterProvider(),
		Propagator:     propagator,
	}
	r.exports, r.stopExports = context.WithCancel(context.Background())
	if !cfg.Enabled {
		return r, nil
	}
	if cfg.Resource == nil {
		return nil, fmt.Errorf("Resource is required: %w", ErrInvalidConfig) //nolint:staticcheck // Preserve the existing diagnostic.
	}
	if cfg.NewSpanExporter == nil && cfg.NewMetricExporter == nil && cfg.PrometheusRegistry == nil {
		return nil, fmt.Errorf("at least one exporter or PrometheusRegistry is required: %w", ErrInvalidConfig)
	}
	if cfg.NewMetricExporter != nil && cfg.PrometheusRegistry != nil {
		return nil, fmt.Errorf("NewMetricExporter and PrometheusRegistry are mutually exclusive: %w", ErrInvalidConfig)
	}

	var spanExporter sdktrace.SpanExporter
	var metricExporter sdkmetric.Exporter
	var err error
	if cfg.NewSpanExporter != nil {
		spanExporter, err = cfg.NewSpanExporter(ctx)
		if err != nil {
			return nil, fmt.Errorf("create span exporter: %w", err)
		}
		if spanExporter == nil {
			return nil, fmt.Errorf("NewSpanExporter returned nil: %w", ErrInvalidConfig)
		}
	}
	if cfg.NewMetricExporter != nil {
		metricExporter, err = cfg.NewMetricExporter(ctx)
		if err != nil {
			return nil, errors.Join(
				fmt.Errorf("create metric exporter: %w", err),
				closeSpanExporter(ctx, spanExporter),
			)
		}
		if metricExporter == nil {
			return nil, errors.Join(
				fmt.Errorf("NewMetricExporter returned nil: %w", ErrInvalidConfig),
				closeSpanExporter(ctx, spanExporter),
			)
		}
	}
	var reader sdkmetric.Reader
	if cfg.PrometheusRegistry != nil {
		reader, err = otelprometheus.New(otelprometheus.WithRegisterer(cfg.PrometheusRegistry))
		if err != nil {
			return nil, errors.Join(fmt.Errorf("create Prometheus reader: %w", err), closeSpanExporter(ctx, spanExporter))
		}
		r.PrometheusHandler = promhttp.HandlerFor(cfg.PrometheusRegistry, promhttp.HandlerOpts{})
	} else if metricExporter != nil {
		r.metricExport = &shutdownMetricExporter{
			Exporter: metricExporter,
			exports:  r.exports,
		}
		reader = sdkmetric.NewPeriodicReader(r.metricExport, cfg.ReaderOptions...)
	}
	if spanExporter != nil {
		r.traceExport = &shutdownSpanExporter{
			exporter: spanExporter,
			exports:  r.exports,
		}
		sampler := cfg.Sampler
		if sampler == nil {
			sampler = sdktrace.ParentBased(sdktrace.AlwaysSample())
		}
		r.traces = sdktrace.NewTracerProvider(
			sdktrace.WithResource(cfg.Resource),
			sdktrace.WithSampler(sampler),
			sdktrace.WithBatcher(r.traceExport, cfg.BatchOptions...),
		)
		r.TracerProvider = r.traces
	}
	if reader != nil {
		opts := []sdkmetric.Option{
			sdkmetric.WithResource(cfg.Resource),
			sdkmetric.WithReader(reader),
		}
		for _, view := range cfg.Views {
			opts = append(opts, sdkmetric.WithView(view))
		}
		r.metrics = sdkmetric.NewMeterProvider(opts...)
		r.MeterProvider = r.metrics
	}
	return r, nil
}

// Shutdown flushes and stops the owned pipelines exactly once. ctx bounds the
// whole call: when it is done, exports are canceled and the remaining telemetry
// is lost. Traces and metrics stop concurrently, so one hung collector does not
// use up the time of the other. Shutdown always waits for exporters to return,
// so they must honor cancellation, and borrowed writers must not block.
// Concurrent and repeated calls wait for the first one and return its result.
func (r *Runtime) Shutdown(ctx context.Context) error {
	r.shutdownOnce.Do(
		func() {
			defer context.AfterFunc(ctx, r.stopExports)()
			var traceErr, metricErr error
			var signals sync.WaitGroup
			signals.Go(func() { traceErr = r.shutdownTraces(ctx) })
			signals.Go(func() { metricErr = r.shutdownMetrics(ctx) })
			signals.Wait()
			errs := []error{traceErr, metricErr}
			if r.output != nil {
				if err := r.output.Close(); err != nil {
					errs = append(errs, fmt.Errorf("close telemetry output: %w", err))
				}
			}
			if r.transport != nil {
				r.transport.CloseIdleConnections()
			}
			r.shutdownErr = errors.Join(errs...)
		},
	)
	return r.shutdownErr
}

func (r *Runtime) shutdownTraces(ctx context.Context) error {
	if r.traces == nil {
		return nil
	}
	r.traceExport.startShutdown()
	var errs []error
	if err := r.traces.ForceFlush(ctx); err != nil {
		errs = append(errs, fmt.Errorf("flush traces: %w", err))
	}
	// If this context could end, the SDK would return while its worker still exports.
	if err := r.traces.Shutdown(context.WithoutCancel(ctx)); err != nil {
		errs = append(errs, fmt.Errorf("shutdown traces: %w", err))
	}
	for _, err := range r.traceExport.shutdownFailures() {
		errs = append(errs, fmt.Errorf("export traces during shutdown: %w", err))
	}
	return errors.Join(errs...)
}

func (r *Runtime) shutdownMetrics(ctx context.Context) error {
	if r.metrics == nil {
		return nil
	}
	if r.metricExport != nil {
		r.metricExport.startShutdown()
	}
	var errs []error
	// The flush waits for a periodic export in progress, which Shutdown cancels.
	if err := r.metrics.ForceFlush(ctx); err != nil {
		errs = append(errs, fmt.Errorf("flush metrics: %w", err))
	}
	// The reader ignores its export timeout if the context has a deadline. r.exports has none.
	if err := r.metrics.Shutdown(r.exports); err != nil {
		errs = append(errs, fmt.Errorf("shutdown metrics: %w", err))
	}
	if r.metricExport != nil {
		exportFailures, exporterShutdownErr := r.metricExport.shutdownFailures()
		for _, err := range exportFailures {
			errs = append(errs, fmt.Errorf("export metrics during shutdown: %w", err))
		}
		if exporterShutdownErr != nil {
			errs = append(errs, fmt.Errorf("shutdown metric exporter: %w", exporterShutdownErr))
		}
	}
	return errors.Join(errs...)
}

func closeSpanExporter(ctx context.Context, exporter sdktrace.SpanExporter) error {
	if exporter == nil {
		return nil
	}
	if err := exporter.Shutdown(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("cleanup span exporter: %w", err)
	}
	return nil
}
