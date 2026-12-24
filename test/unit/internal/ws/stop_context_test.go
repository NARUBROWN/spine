package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wsadapter "github.com/NARUBROWN/spine/contract/websocket"
	"github.com/NARUBROWN/spine/internal/configuration"
	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/invoker"
	"github.com/NARUBROWN/spine/pkg/boot"
	pkgws "github.com/NARUBROWN/spine/pkg/ws"
)

type hungHandlerController struct {
	started chan struct{}
	release chan struct{}
}

func (c *hungHandlerController) Handle() {
	close(c.started)
	<-c.release
}

type oneMessageConnection struct {
	sent    atomic.Bool
	closed  chan struct{}
	once    sync.Once
	closes  atomic.Int32
	onClose func()
}

func (c *oneMessageConnection) ReadMessage() (int, []byte, error) {
	if c.sent.CompareAndSwap(false, true) {
		return pkgws.TextMessage, []byte("hello"), nil
	}
	<-c.closed
	return 0, nil, errors.New("closed")
}
func (*oneMessageConnection) WriteMessage(int, []byte, time.Time) error { return nil }
func (*oneMessageConnection) Ping(time.Time) error                      { return nil }
func (*oneMessageConnection) WriteClose(int, string, time.Time) error   { return nil }
func (c *oneMessageConnection) Close() error {
	c.closes.Add(1)
	c.once.Do(func() {
		close(c.closed)
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

type staticWSAdapter struct{ conn wsadapter.Connection }

func (a staticWSAdapter) Upgrade(http.ResponseWriter, *http.Request) (wsadapter.Connection, error) {
	return a.conn, nil
}

func TestRuntimeStopContextRejectsNilContext(t *testing.T) {
	runtime, _ := newTestRuntime(t, &cancellationController{}, (*cancellationController).Wait, boot.WebSocketOptions{})
	if err := runtime.StopContext(nil); err == nil {
		t.Fatal("expected error for nil context")
	}
}

func TestRuntimeStopContextBoundsWaitAndJoinsBackgroundCleanup(t *testing.T) {
	controller := &hungHandlerController{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	conn := &oneMessageConnection{closed: make(chan struct{})}
	registry := NewRegistry()
	if err := registry.Register("/ws", (*hungHandlerController).Handle); err != nil {
		t.Fatal(err)
	}
	c := container.New()
	if err := c.RegisterConstructor(func() *hungHandlerController { return controller }); err != nil {
		t.Fatal(err)
	}
	runtime := NewRuntime(invoker.NewInvoker(c), staticWSAdapter{conn: conn}, configuration.WebSocketOptions{
		WriteTimeout: time.Second,
	}, nil)
	registration := registry.Registrations()[0]

	handled := make(chan struct{})
	go func() {
		defer close(handled)
		runtime.HandleConn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://example.test/", nil), registration)
	}()

	select {
	case <-controller.started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	start := time.Now()
	err := runtime.StopContext(shortCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StopContext error = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("StopContext blocked too long: %v", elapsed)
	}
	if conn.closes.Load() != 1 {
		t.Fatalf("expected connection Close to be attempted before handler exited, got %d", conn.closes.Load())
	}

	close(controller.release)

	joinCtx, cancelJoin := context.WithTimeout(context.Background(), time.Second)
	defer cancelJoin()
	if err := runtime.StopContext(joinCtx); err != nil {
		t.Fatalf("subsequent StopContext failed: %v", err)
	}
	runtime.Stop()

	select {
	case <-handled:
	case <-time.After(time.Second):
		t.Fatal("handler goroutine did not exit")
	}
}

func TestRuntimeStopContextReturnsPanicErrorWithoutPanickingCaller(t *testing.T) {
	cause := errors.New("adapter cleanup panic")
	broken := &shutdownPanicConnection{writePanic: cause}
	healthy := &shutdownPanicConnection{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime := &Runtime{
		ctx:     ctx,
		cancel:  cancel,
		options: normalizedWebSocketOptions{WriteTimeout: time.Second},
		conns: map[string]*trackedConn{
			"broken":  {conn: broken},
			"healthy": {conn: healthy},
		},
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	err := runtime.StopContext(stopCtx)
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("StopContext error = %v, want wrapped %v", err, cause)
	}
	if broken.closes != 1 || healthy.closes != 1 {
		t.Fatalf("every Close must be attempted: broken=%d healthy=%d", broken.closes, healthy.closes)
	}
	if again := runtime.StopContext(stopCtx); again != err {
		t.Fatalf("repeated StopContext changed error: got %v want %v", again, err)
	}
}

func TestRuntimeStopContextBoundsWriteCloseAndStillClosesConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	conn := &shutdownGateConnection{entered: entered, release: release}
	runtime := &Runtime{
		ctx:     ctx,
		cancel:  cancel,
		options: normalizedWebSocketOptions{WriteTimeout: 5 * time.Second},
		conns: map[string]*trackedConn{
			"slow": {conn: conn},
		},
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	start := time.Now()
	_ = runtime.StopContext(shortCtx)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("StopContext ignored short deadline during WriteClose: %v", elapsed)
	}

	joinCtx, cancelJoin := context.WithTimeout(context.Background(), time.Second)
	defer cancelJoin()
	if err := runtime.StopContext(joinCtx); err != nil {
		t.Fatalf("join StopContext failed: %v", err)
	}
	if conn.closes != 1 {
		t.Fatalf("connection Close count = %d, want 1", conn.closes)
	}
	close(release)
}
