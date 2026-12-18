package bootstrap

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	adapter "github.com/NARUBROWN/spine/contract/http"
	wsadapter "github.com/NARUBROWN/spine/contract/websocket"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/event/consumer"
	"github.com/NARUBROWN/spine/internal/ws"
	"github.com/NARUBROWN/spine/pkg/boot"
	pkgws "github.com/NARUBROWN/spine/pkg/ws"
)

type shutdownBudgetHTTPAdapter struct {
	serveStarted  chan struct{}
	serveOnce     sync.Once
	shutdownFn    func(context.Context) error
	shutdownCalls atomic.Int32
	listenerAddr  atomic.Value
	stopServe     chan struct{}
}

func newShutdownBudgetHTTPAdapter(shutdownFn func(context.Context) error) *shutdownBudgetHTTPAdapter {
	return &shutdownBudgetHTTPAdapter{
		serveStarted: make(chan struct{}),
		shutdownFn:   shutdownFn,
		stopServe:    make(chan struct{}),
	}
}

func (a *shutdownBudgetHTTPAdapter) StopAccepting() {}

func (a *shutdownBudgetHTTPAdapter) Serve(l net.Listener, _ ...adapter.ServeOption) error {
	a.listenerAddr.Store(l.Addr().String())
	a.serveOnce.Do(func() { close(a.serveStarted) })
	<-a.stopServe
	return adapter.ErrServerClosed
}

func (a *shutdownBudgetHTTPAdapter) Shutdown(ctx context.Context) error {
	a.shutdownCalls.Add(1)
	var err error
	if a.shutdownFn != nil {
		err = a.shutdownFn(ctx)
	}
	select {
	case <-a.stopServe:
	default:
		close(a.stopServe)
	}
	return err
}

type hungWSController struct {
	started chan struct{}
	release chan struct{}
}

func (c *hungWSController) Handle() {
	close(c.started)
	<-c.release
}

type hungWSConn struct {
	sent   atomic.Bool
	closed chan struct{}
	once   sync.Once
	closes atomic.Int32
}

func (c *hungWSConn) ReadMessage() (int, []byte, error) {
	if c.sent.CompareAndSwap(false, true) {
		return pkgws.TextMessage, []byte("ping"), nil
	}
	<-c.closed
	return 0, nil, errors.New("closed")
}
func (*hungWSConn) WriteMessage(int, []byte, time.Time) error { return nil }
func (*hungWSConn) Ping(time.Time) error                      { return nil }
func (*hungWSConn) WriteClose(int, string, time.Time) error   { return nil }
func (c *hungWSConn) Close() error {
	c.closes.Add(1)
	c.once.Do(func() { close(c.closed) })
	return nil
}

type hungWSAdapter struct{ conn wsadapter.Connection }

func (a hungWSAdapter) Upgrade(http.ResponseWriter, *http.Request) (wsadapter.Connection, error) {
	return a.conn, nil
}

type hungConsumerController struct {
	started chan struct{}
	release chan struct{}
}

func (c *hungConsumerController) Consume() {
	close(c.started)
	<-c.release
}

type singleDeliveryStub struct{}

func (singleDeliveryStub) Message() eventadapter.Message {
	return eventadapter.Message{EventName: "orders"}
}
func (singleDeliveryStub) Ack(context.Context) error  { return nil }
func (singleDeliveryStub) Nack(context.Context) error { return nil }

type hungEventReader struct {
	sent   atomic.Bool
	closes atomic.Int32
}

func (r *hungEventReader) Read(ctx context.Context) (eventadapter.Delivery, error) {
	if r.sent.CompareAndSwap(false, true) {
		return singleDeliveryStub{}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (r *hungEventReader) Close(context.Context) error { r.closes.Add(1); return nil }

func TestShutdownBudgetHTTPAdapterHangStillRunsDownstreamCleanupBeforeTimeout(t *testing.T) {
	const shutdownTimeout = 400 * time.Millisecond

	var (
		httpHadDeadline      atomic.Bool
		httpBudgetRemaining  atomic.Int64
		transportHadDeadline atomic.Bool
		transportRan         atomic.Bool
		hookHadDeadline      atomic.Bool
		hookRan              atomic.Bool
		pubHadDeadline       atomic.Bool
		pubRan               atomic.Bool
	)

	httpAdapter := newShutdownBudgetHTTPAdapter(func(ctx context.Context) error {
		if dl, ok := ctx.Deadline(); ok {
			httpHadDeadline.Store(true)
			httpBudgetRemaining.Store(int64(time.Until(dl)))
		}
		<-ctx.Done()
		return ctx.Err()
	})
	httpFactory := &configurableFactory{
		capabilities: adapter.Capabilities{ContractVersion: adapter.ContractVersion},
		newAdapter:   func(adapter.Config) (adapter.HTTPAdapter, error) { return httpAdapter, nil },
	}

	reader := &eventReaderStub{started: make(chan struct{})}
	publisher := &eventPublisherStub{}
	eventFactory := eventFactoryStub{
		consume: true,
		publish: true,
		reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
			return reader, nil
		},
		publisher: func(context.Context) (eventadapter.Publisher, error) {
			return publisher, nil
		},
	}

	consumerRegistry := consumer.NewRegistry()
	if err := consumerRegistry.Register("orders", (*testController).Consume); err != nil {
		t.Fatal(err)
	}

	transport := callbackTransport{
		stop: func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
				transportHadDeadline.Store(true)
			}
			transportRan.Store(true)
			return nil
		},
	}

	config := Config{
		Address:            "127.0.0.1:0",
		HTTP:               &boot.HTTPOptions{},
		HTTPAdapterFactory: httpFactory,
		Constructors:       []any{func() *testController { return &testController{} }},
		ConsumerRegistry:   consumerRegistry,
		EventAdapters: []EventAdapterBinding{{
			Name:    "events",
			Factory: eventFactory,
			Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: 1}},
		}},
		CustomTransports: []core.CustomTransport{transport},
		ShutdownHooks: []any{func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
				hookHadDeadline.Store(true)
			}
			hookRan.Store(true)
			return nil
		}},
		ShutdownTimeout: shutdownTimeout,
	}

	// Verify publisher context deadline too using a prepared publisher wrapper via Prepare+Close,
	// and verify live listener closure + full RunContext shutdown here.
	runCtx, cancelRun := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunContext(runCtx, config)
	}()

	select {
	case <-httpAdapter.serveStarted:
	case <-time.After(time.Second):
		t.Fatal("HTTP adapter Serve did not start")
	}
	select {
	case <-reader.started:
	case <-time.After(time.Second):
		t.Fatal("consumer reader did not start")
	}

	shutdownStart := time.Now()
	cancelRun()

	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunContext did not finish")
	}
	elapsed := time.Since(shutdownStart)

	if elapsed >= shutdownTimeout {
		t.Fatalf("shutdown consumed full timeout (%v >= %v); downstream cleanup may have raced with timeout", elapsed, shutdownTimeout)
	}
	if !httpHadDeadline.Load() {
		t.Fatal("HTTP adapter Shutdown must receive a context with a deadline")
	}
	if got := time.Duration(httpBudgetRemaining.Load()); got >= shutdownTimeout {
		t.Fatalf("HTTP adapter budget (%v) must be strictly less than ShutdownTimeout (%v) when downstream cleanup exists", got, shutdownTimeout)
	}
	if !errors.Is(runErr, context.DeadlineExceeded) || !strings.Contains(runErr.Error(), "HTTP adapter") {
		t.Fatalf("RunContext error = %v, want HTTP adapter deadline exceeded", runErr)
	}
	if reader.closes.Load() != 1 {
		t.Fatalf("consumer reader Close count = %d, want 1", reader.closes.Load())
	}
	if !transportRan.Load() || !transportHadDeadline.Load() {
		t.Fatalf("transport did not run with live deadline: ran=%v deadline=%v", transportRan.Load(), transportHadDeadline.Load())
	}
	if !hookRan.Load() || !hookHadDeadline.Load() {
		t.Fatalf("shutdown hook did not run with live deadline: ran=%v deadline=%v", hookRan.Load(), hookHadDeadline.Load())
	}
	if publisher.closes.Load() != 1 {
		t.Fatalf("publisher Close count = %d, want 1", publisher.closes.Load())
	}

	// Verify the managed listener was closed so dialing its address fails.
	addr, _ := httpAdapter.listenerAddr.Load().(string)
	if conn, err := net.DialTimeout("tcp", addr, 50*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatalf("HTTP listener on %s was not closed", addr)
	}

	// Also verify direct publisher.close receives a bounded context with a deadline.
	prepared, err := Prepare(context.Background(), Config{ShutdownTimeout: shutdownTimeout})
	if err != nil {
		t.Fatal(err)
	}
	prepared.publishers = append(prepared.publishers, publisherCloser{
		name: "probe",
		close: func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
				pubHadDeadline.Store(true)
			}
			pubRan.Store(true)
			return nil
		},
	})
	if err := prepared.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !pubRan.Load() || !pubHadDeadline.Load() {
		t.Fatalf("publisher close did not receive a live deadline context: ran=%v deadline=%v", pubRan.Load(), pubHadDeadline.Load())
	}
}

func TestShutdownBudgetHungWebSocketHandlerStillRunsDownstreamCleanupBeforeTimeout(t *testing.T) {
	const shutdownTimeout = 400 * time.Millisecond

	wsController := &hungWSController{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseWS := func() { releaseOnce.Do(func() { close(wsController.release) }) }
	defer releaseWS()

	wsConn := &hungWSConn{closed: make(chan struct{})}
	wsRegistry := ws.NewRegistry()
	if err := wsRegistry.Register("/ws", (*hungWSController).Handle); err != nil {
		t.Fatal(err)
	}

	var (
		httpShutdownRan atomic.Bool
		httpHadDeadline atomic.Bool
		transportRan    atomic.Bool
		hookRan         atomic.Bool
		hookHadDeadline atomic.Bool
		pubRan          atomic.Bool
		pubHadDeadline  atomic.Bool
	)
	httpAdapter := newShutdownBudgetHTTPAdapter(func(ctx context.Context) error {
		httpShutdownRan.Store(true)
		if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
			httpHadDeadline.Store(true)
		}
		return nil
	})
	httpFactory := &upgradeConfigurableFactory{
		configurableFactory: configurableFactory{
			capabilities: adapter.Capabilities{ContractVersion: adapter.ContractVersion, NetHTTPUpgrade: true},
			newAdapter:   func(adapter.Config) (adapter.HTTPAdapter, error) { return httpAdapter, nil },
		},
	}

	reader := &eventReaderStub{}
	eventFactory := eventFactoryStub{
		consume: true,
		reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
			return reader, nil
		},
	}
	consumerRegistry := consumer.NewRegistry()
	if err := consumerRegistry.Register("orders", (*testController).Consume); err != nil {
		t.Fatal(err)
	}

	prepared, err := Prepare(context.Background(), Config{
		HTTP:                    &boot.HTTPOptions{},
		HTTPAdapterFactory:      httpFactory,
		WebSocketAdapterFactory: &testWSFactory{version: wsadapter.ContractVersion, instance: hungWSAdapter{conn: wsConn}},
		WebSocketRegistry:       wsRegistry,
		ConsumerRegistry:        consumerRegistry,
		EventAdapters: []EventAdapterBinding{{
			Name:    "events",
			Factory: eventFactory,
			Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: 1}},
		}},
		Constructors: []any{
			func() *hungWSController { return wsController },
			func() *testController { return &testController{} },
		},
		CustomTransports: []core.CustomTransport{callbackTransport{
			stop: func(ctx context.Context) error {
				if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
					return errors.New("transport missing live deadline")
				}
				transportRan.Store(true)
				return nil
			},
		}},
		ShutdownHooks: []any{func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
				hookHadDeadline.Store(true)
			}
			hookRan.Store(true)
			return nil
		}},
		ShutdownTimeout: shutdownTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	prepared.listener = &managedHTTPListener{Listener: listener}
	prepared.publishers = append(prepared.publishers, publisherCloser{
		name: "probe",
		close: func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
				pubHadDeadline.Store(true)
			}
			pubRan.Store(true)
			return nil
		},
	})

	wsHandled := make(chan struct{})
	go func() {
		defer close(wsHandled)
		prepared.wsRuntime.HandleConn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://example.test/ws", nil), wsRegistry.Registrations()[0])
	}()

	select {
	case <-wsController.started:
	case <-time.After(time.Second):
		t.Fatal("WS handler did not start")
	}

	start := time.Now()
	closeErr := prepared.closeWithTimeout()
	elapsed := time.Since(start)

	if elapsed >= shutdownTimeout {
		t.Fatalf("closeWithTimeout took %v >= %v with hung WS handler", elapsed, shutdownTimeout)
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) || !strings.Contains(closeErr.Error(), "WebSocket runtime") {
		t.Fatalf("closeErr = %v, want WebSocket runtime deadline exceeded", closeErr)
	}
	if !httpShutdownRan.Load() || !httpHadDeadline.Load() {
		t.Fatalf("HTTP adapter did not run with live deadline: ran=%v deadline=%v", httpShutdownRan.Load(), httpHadDeadline.Load())
	}
	if conn, err := net.DialTimeout("tcp", listener.Addr().String(), 50*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("listener was not closed")
	}
	if reader.closes.Load() != 1 {
		t.Fatalf("consumer reader Close count = %d, want 1", reader.closes.Load())
	}
	if !transportRan.Load() {
		t.Fatal("custom transport did not stop")
	}
	if !hookRan.Load() || !hookHadDeadline.Load() {
		t.Fatalf("shutdown hook did not run with live deadline: ran=%v deadline=%v", hookRan.Load(), hookHadDeadline.Load())
	}
	if !pubRan.Load() || !pubHadDeadline.Load() {
		t.Fatalf("publisher did not close with live deadline: ran=%v deadline=%v", pubRan.Load(), pubHadDeadline.Load())
	}

	releaseWS()
	select {
	case <-wsHandled:
	case <-time.After(time.Second):
		t.Fatal("WS handler did not exit after release")
	}
	joinCtx, cancelJoin := context.WithTimeout(context.Background(), time.Second)
	defer cancelJoin()
	if err := prepared.wsRuntime.StopContext(joinCtx); err != nil {
		t.Fatalf("wsRuntime background cleanup join failed: %v", err)
	}
}

func TestShutdownBudgetHungConsumerStillRunsTransportsHooksAndPublishers(t *testing.T) {
	const shutdownTimeout = 400 * time.Millisecond

	controller := &hungConsumerController{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer close(controller.release)

	reader := &hungEventReader{}
	publisher := &eventPublisherStub{}
	eventFactory := eventFactoryStub{
		consume: true,
		publish: true,
		reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
			return reader, nil
		},
		publisher: func(context.Context) (eventadapter.Publisher, error) {
			return publisher, nil
		},
	}
	registry := consumer.NewRegistry()
	if err := registry.Register("orders", (*hungConsumerController).Consume); err != nil {
		t.Fatal(err)
	}

	var transportRan, hookRan atomic.Bool
	runCtx, cancelRun := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunContext(runCtx, Config{
			Constructors:     []any{func() *hungConsumerController { return controller }},
			ConsumerRegistry: registry,
			EventAdapters: []EventAdapterBinding{{
				Name:    "events",
				Factory: eventFactory,
				Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: 1}},
			}},
			CustomTransports: []core.CustomTransport{callbackTransport{
				stop: func(ctx context.Context) error {
					if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
						return errors.New("transport missing live deadline")
					}
					transportRan.Store(true)
					return nil
				},
			}},
			ShutdownHooks: []any{func(ctx context.Context) error {
				if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
					return errors.New("hook missing live deadline")
				}
				hookRan.Store(true)
				return nil
			}},
			ShutdownTimeout: shutdownTimeout,
		})
	}()

	select {
	case <-controller.started:
	case <-time.After(time.Second):
		t.Fatal("consumer did not start")
	}

	start := time.Now()
	cancelRun()

	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunContext did not return")
	}
	elapsed := time.Since(start)

	if elapsed >= shutdownTimeout {
		t.Fatalf("shutdown took %v >= %v with hung consumer", elapsed, shutdownTimeout)
	}
	if !errors.Is(runErr, context.DeadlineExceeded) || !strings.Contains(runErr.Error(), "events consumer") {
		t.Fatalf("runErr = %v, want events consumer deadline exceeded", runErr)
	}
	if !transportRan.Load() || !hookRan.Load() || publisher.closes.Load() != 1 {
		t.Fatalf("downstream cleanup missed: transport=%v hook=%v pub=%d", transportRan.Load(), hookRan.Load(), publisher.closes.Load())
	}
}

func TestShutdownBudgetHungHookDoesNotStarveLaterHooksOrPublishers(t *testing.T) {
	const shutdownTimeout = 400 * time.Millisecond

	var secondHookRan, secondHookHadDeadline, pubRan, pubHadDeadline atomic.Bool
	prepared, err := Prepare(context.Background(), Config{
		ShutdownHooks: []any{
			func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
			func(ctx context.Context) error {
				if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
					secondHookHadDeadline.Store(true)
				}
				secondHookRan.Store(true)
				return nil
			},
		},
		ShutdownTimeout: shutdownTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared.publishers = append(prepared.publishers, publisherCloser{
		name: "probe",
		close: func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
				pubHadDeadline.Store(true)
			}
			pubRan.Store(true)
			return nil
		},
	})

	start := time.Now()
	closeErr := prepared.closeWithTimeout()
	elapsed := time.Since(start)

	if elapsed >= shutdownTimeout {
		t.Fatalf("closeWithTimeout took %v >= %v", elapsed, shutdownTimeout)
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) || !strings.Contains(closeErr.Error(), "shutdown hook[0]") {
		t.Fatalf("closeErr = %v, want shutdown hook[0] deadline exceeded", closeErr)
	}
	if !secondHookRan.Load() || !secondHookHadDeadline.Load() {
		t.Fatalf("second hook missed live deadline: ran=%v deadline=%v", secondHookRan.Load(), secondHookHadDeadline.Load())
	}
	if !pubRan.Load() || !pubHadDeadline.Load() {
		t.Fatalf("publisher missed live deadline: ran=%v deadline=%v", pubRan.Load(), pubHadDeadline.Load())
	}
}
