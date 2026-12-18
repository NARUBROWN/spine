package consumer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/invoker"
)

type blockingWorkerController struct {
	started chan struct{}
	release chan struct{}
}

func (c *blockingWorkerController) Handle() {
	close(c.started)
	<-c.release
}

type blockingStopReader struct {
	sent     atomic.Bool
	closeErr error
	closes   atomic.Int32
	onClose  func()
}

func (r *blockingStopReader) Read(ctx context.Context) (*Message, error) {
	if r.sent.CompareAndSwap(false, true) {
		return &Message{EventName: "orders"}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *blockingStopReader) Close() error {
	r.closes.Add(1)
	if r.onClose != nil {
		r.onClose()
	}
	return r.closeErr
}

type singleReaderFactory struct {
	reader Reader
}

func (f singleReaderFactory) Build(Registration) (Reader, error) {
	return f.reader, nil
}

func TestRuntimeStopContextRejectsNilContext(t *testing.T) {
	registry := NewRegistry()
	r := NewRuntime(registry, &runtimeTestFactory{}, newRuntimeInvoker(t), nil)
	if err := r.StopContext(nil); err == nil {
		t.Fatal("expected error for nil context")
	}
}

func TestRuntimeStopContextBoundsHungWorkerAndJoinsCleanupResult(t *testing.T) {
	controller := &blockingWorkerController{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	closeCause := errors.New("reader close failed after drain")
	reader := &blockingStopReader{closeErr: closeCause}

	registry := NewRegistry()
	if err := registry.Register("orders", (*blockingWorkerController).Handle); err != nil {
		t.Fatal(err)
	}
	c := container.New()
	if err := c.RegisterConstructor(func() *blockingWorkerController { return controller }); err != nil {
		t.Fatal(err)
	}
	r := NewRuntime(registry, singleReaderFactory{reader: reader}, invoker.NewInvoker(c), nil)
	r.Start(context.Background())

	select {
	case <-controller.started:
	case <-time.After(time.Second):
		t.Fatal("consumer worker did not start")
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	start := time.Now()
	err := r.StopContext(shortCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StopContext error = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("StopContext blocked too long: %v", elapsed)
	}

	close(controller.release)

	joinCtx, cancelJoin := context.WithTimeout(context.Background(), time.Second)
	defer cancelJoin()
	finalErr := r.StopContext(joinCtx)
	if !errors.Is(finalErr, closeCause) {
		t.Fatalf("subsequent StopContext error = %v, want %v", finalErr, closeCause)
	}
	if again := r.Stop(); again != finalErr {
		t.Fatalf("Stop result changed: got %v want %v", again, finalErr)
	}
	if reader.closes.Load() != 1 {
		t.Fatalf("reader Close count = %d, want 1", reader.closes.Load())
	}
}

func TestRuntimeStopContextBoundsHungPreparedReaderClose(t *testing.T) {
	closeStarted := make(chan struct{})
	closeRelease := make(chan struct{})
	closeCause := errors.New("prepared reader close failed")
	reader := &blockingStopReader{
		closeErr: closeCause,
		onClose: func() {
			close(closeStarted)
			<-closeRelease
		},
	}

	registry := NewRegistry()
	if err := registry.Register("orders", (*runtimeTestController).Handle); err != nil {
		t.Fatal(err)
	}
	r := NewRuntime(registry, singleReaderFactory{reader: reader}, newRuntimeInvoker(t), nil)
	if err := r.PrepareWithRetry(context.Background()); err != nil {
		t.Fatal(err)
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	err := r.StopContext(shortCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StopContext error = %v, want DeadlineExceeded", err)
	}

	select {
	case <-closeStarted:
	case <-time.After(time.Second):
		t.Fatal("prepared reader Close did not start")
	}
	close(closeRelease)

	joinCtx, cancelJoin := context.WithTimeout(context.Background(), time.Second)
	defer cancelJoin()
	finalErr := r.StopContext(joinCtx)
	if !errors.Is(finalErr, closeCause) {
		t.Fatalf("subsequent StopContext error = %v, want %v", finalErr, closeCause)
	}
	if reader.closes.Load() != 1 {
		t.Fatalf("reader Close count = %d, want 1", reader.closes.Load())
	}
}
