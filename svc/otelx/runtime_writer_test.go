package otelx

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestShutdownJoinsBlockedStdoutWriterBeforeCallerClosesIt(t *testing.T) {
	writer := &blockingWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(writer.release) }) }
	defer release()
	r, err := Open(
		context.Background(),
		RuntimeConfig{
			Enabled:         true,
			Resource:        resource.Empty(),
			NewSpanExporter: stdoutFactory(writer),
			BatchOptions: []sdktrace.BatchSpanProcessorOption{
				sdktrace.WithMaxExportBatchSize(1),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	_, span := r.TracerProvider.Tracer("test").Start(context.Background(), "blocked write")
	span.End()
	<-writer.entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := make(chan error, 1)
	go func() { result <- r.Shutdown(ctx) }()
	select {
	case err := <-result:
		t.Fatalf("shutdown returned before the stdout write completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if writer.closed.Load() {
		t.Fatal("runtime closed the borrowed writer")
	}
	release()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("lost canceled preliminary flush: %v", err)
	}
	if writer.closed.Load() || writer.writeAfterClose.Load() {
		t.Fatal("runtime closed the writer or wrote after close")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

type blockingWriter struct {
	entered         chan struct{}
	release         chan struct{}
	startOnce       sync.Once
	closed          atomic.Bool
	writeAfterClose atomic.Bool
}

func (w *blockingWriter) Write(data []byte) (int, error) {
	w.startOnce.Do(func() { close(w.entered) })
	<-w.release
	if w.closed.Load() {
		w.writeAfterClose.Store(true)
		return 0, errors.New("writer closed")
	}
	return len(data), nil
}

func (w *blockingWriter) Close() error {
	w.closed.Store(true)
	return nil
}
