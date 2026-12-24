package otelx_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/velmie/x/svc/confload"
	"github.com/velmie/x/svc/otelx"
	"github.com/velmie/x/svc/validation"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

func TestServiceConfigOnlyValidationAndIdentity(t *testing.T) {
	cfg := otelx.ServiceConfig{
		Enabled:       true,
		TraceProtocol: "stdout",
		StdoutFile:    "unused",
		MetricsMode:   "prometheus",
		Environment:   "test",
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment=external")
	if err := otelx.ValidateServiceConfig(cfg); err != nil {
		t.Fatalf("config-only validation: %v", err)
	}
	_, err := otelx.SetupService(t.Context(), cfg, resource.NewSchemaless(attribute.String("service.name", "test"), attribute.String("service.version", "1")))
	var validationErr *validation.Error
	if !errors.Is(err, otelx.ErrInvalidConfig) || errors.As(err, &validationErr) {
		t.Fatalf("environment failure is not a plain configuration error: %v", err)
	}
	if !strings.Contains(err.Error(), "OTEL_RESOURCE_ATTRIBUTES") || !strings.Contains(err.Error(), "unset") {
		t.Fatalf("environment failure does not name the variable and expectation: %v", err)
	}
	if err := os.Unsetenv("OTEL_RESOURCE_ATTRIBUTES"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		res   *resource.Resource
		field string
	}{
		{
			name:  "nil",
			field: "service.name",
		},
		{
			name:  "missing",
			res:   resource.NewSchemaless(attribute.String("service.version", "1")),
			field: "service.name",
		},
		{
			name:  "non-string",
			res:   resource.NewSchemaless(attribute.String("service.name", "test"), attribute.Int("service.version", 1)),
			field: "service.version",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := otelx.SetupService(t.Context(), cfg, tc.res)
			var failure *validation.Error
			if !errors.Is(err, otelx.ErrInvalidConfig) || errors.As(err, &failure) {
				t.Fatalf("identity failure is not a plain configuration error: %v", err)
			}
			if !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), "string") {
				t.Fatalf("identity failure does not name the attribute and format: %v", err)
			}
		})
	}
	cfg.BatchTimeout = -time.Second
	err = otelx.ValidateServiceConfig(cfg)
	if !errors.As(err, &validationErr) || !errors.Is(err, otelx.ErrInvalidConfig) || !strings.Contains(err.Error(), "batch_timeout") {
		t.Fatalf("config failure: %v", err)
	}
}

func TestServiceTimingDefaultsAndNegativeValues(t *testing.T) {
	cfg, err := confload.LoadInto[otelx.ServiceConfig](confload.New())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BatchTimeout != 5*time.Second || cfg.MetricInterval != time.Minute || cfg.ExportTimeout != time.Second {
		t.Fatalf("defaults: %+v", cfg)
	}
	base := otelx.ServiceConfig{
		Enabled:       true,
		TraceProtocol: "stdout",
		StdoutFile:    "unused",
		MetricsMode:   "prometheus",
		Environment:   "test",
	}
	for _, tc := range []struct {
		name string
		set  func(*otelx.ServiceConfig)
	}{
		{
			name: "batch_timeout",
			set:  func(c *otelx.ServiceConfig) { c.BatchTimeout = -1 },
		},
		{
			name: "metric_interval",
			set:  func(c *otelx.ServiceConfig) { c.MetricInterval = -1 },
		},
		{
			name: "export_timeout",
			set:  func(c *otelx.ServiceConfig) { c.ExportTimeout = -1 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.set(&cfg)
			err := otelx.ValidateServiceConfig(cfg)
			var validationErr *validation.Error
			if !errors.As(err, &validationErr) || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("negative duration: %v", err)
			}
		})
	}
}

func TestServiceExportIntervals(t *testing.T) {
	for _, tc := range []struct {
		name           string
		batchTimeout   time.Duration
		metricInterval time.Duration
		wantTraces     time.Duration
		wantMetrics    time.Duration
	}{
		{
			name:        "defaults",
			wantTraces:  5 * time.Second,
			wantMetrics: time.Minute,
		},
		{
			name:           "configured",
			batchTimeout:   100 * time.Millisecond,
			metricInterval: time.Second,
			wantTraces:     100 * time.Millisecond,
			wantMetrics:    time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The collector stays outside the bubble, because its open listener would stop the fake clock.
			var traces, metrics atomic.Int64
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/traces":
					traces.Add(1)
				case "/v1/metrics":
					metrics.Add(1)
				}
				// An idle connection would stop the fake clock as well.
				w.Header().Set("Connection", "close")
			}))
			defer collector.Close()
			synctest.Test(t, func(t *testing.T) {
				rt, err := otelx.SetupService(
					t.Context(),
					otelx.ServiceConfig{
						Enabled:        true,
						TraceProtocol:  "http",
						Endpoint:       strings.TrimPrefix(collector.URL, "http://"),
						LocalPlaintext: true,
						Environment:    "test",
						SampleRatio:    1,
						BatchTimeout:   tc.batchTimeout,
						MetricInterval: tc.metricInterval,
					},
					exportResource(),
				)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := rt.Shutdown(context.Background()); err != nil {
						t.Error(err)
					}
				}()
				started := time.Now()
				produceExport(t, rt)
				for _, signal := range []struct {
					name    string
					exports *atomic.Int64
					want    time.Duration
				}{
					{
						name:    "traces",
						exports: &traces,
						want:    tc.wantTraces,
					},
					{
						name:    "metrics",
						exports: &metrics,
						want:    tc.wantMetrics,
					},
				} {
					time.Sleep(time.Until(started.Add(signal.want - time.Millisecond)))
					if got := signal.exports.Load(); got != 0 {
						t.Errorf("%s: %d exports before %v", signal.name, got, signal.want)
					}
					time.Sleep(2 * time.Millisecond)
					if got := signal.exports.Load(); got != 1 {
						t.Errorf("%s: %d exports after %v, want 1", signal.name, got, signal.want)
					}
				}
			})
		})
	}
}

func TestServiceConfiguredExportTimeout(t *testing.T) {
	canceled := make(chan struct{}, 1)
	release := make(chan struct{})
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("read collector request: %v", err)
			return
		}
		select {
		case <-r.Context().Done():
		case <-release:
			return
		}
		select {
		case canceled <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(func() { close(release); collector.Close() })
	cfg := otelx.ServiceConfig{
		Enabled:        true,
		TraceProtocol:  "http",
		Endpoint:       strings.TrimPrefix(collector.URL, "http://"),
		LocalPlaintext: true,
		Environment:    "test",
		SampleRatio:    1,
		MetricsMode:    "prometheus",
		BatchTimeout:   20 * time.Millisecond,
		ExportTimeout:  80 * time.Millisecond,
	}
	res := resource.NewSchemaless(attribute.String("service.name", "test"), attribute.String("service.version", "1"))
	rt, err := otelx.SetupService(t.Context(), cfg, res)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rt.Shutdown(context.Background()); err != nil && !strings.Contains(strings.ToLower(err.Error()), "timeout") {
			t.Errorf("shutdown telemetry: %v", err)
		}
	})
	_, span := rt.TracerProvider.Tracer("test").Start(t.Context(), "span")
	span.End()
	select {
	case <-canceled:
	case <-time.After(750 * time.Millisecond):
		t.Fatal("export was not canceled within configured timeout")
	}
}

func TestServiceEmptyResourceAttributesAreUnset(t *testing.T) {
	cfg := otelx.ServiceConfig{
		Enabled:       true,
		TraceProtocol: "stdout",
		StdoutFile:    filepath.Join(t.TempDir(), "traces.json"),
		MetricsMode:   "prometheus",
		Environment:   "test",
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	identity := resource.NewSchemaless(attribute.String("service.name", "test"), attribute.String("service.version", "1"))
	runtime, err := otelx.SetupService(t.Context(), cfg, identity)
	if err != nil {
		t.Fatalf("empty OTEL_RESOURCE_ATTRIBUTES must behave as unset: %v", err)
	}
	if err := runtime.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
