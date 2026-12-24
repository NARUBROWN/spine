package consumer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	validation "github.com/NARUBROWN/spine/contract/validator"
	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/invoker"
	"github.com/NARUBROWN/spine/pkg/boot"
)

type failureTestDTO struct {
	ID string `json:"id"`
}

type failureTestController struct {
	mu       sync.Mutex
	received []failureTestDTO
	err      error
	panicVal any
}

func (c *failureTestController) HandleDTO(dto failureTestDTO) error {
	if c.panicVal != nil {
		panic(c.panicVal)
	}
	if c.err != nil {
		return c.err
	}
	c.mu.Lock()
	c.received = append(c.received, dto)
	c.mu.Unlock()
	return nil
}

func (c *failureTestController) Received() []failureTestDTO {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]failureTestDTO, len(c.received))
	copy(out, c.received)
	return out
}

type failureTestValidator func(context.Context, any) error

func (f failureTestValidator) Validate(ctx context.Context, value any) error { return f(ctx, value) }

func newFailureTestInvoker(t *testing.T, ctrl *failureTestController) *invoker.Invoker {
	t.Helper()
	ctr := container.New()
	if err := ctr.RegisterConstructor(func() *failureTestController { return ctrl }); err != nil {
		t.Fatal(err)
	}
	return invoker.NewInvoker(ctr)
}

func TestRuntime_FailureHandlerClassifiesDecodeAndValidationAndQuarantinesWithoutRebuildingReader(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register("orders.created", (*failureTestController).HandleDTO); err != nil {
		t.Fatalf("register consumer: %v", err)
	}

	ctrl := &failureTestController{}
	validator := failureTestValidator(func(_ context.Context, value any) error {
		dto := value.(failureTestDTO)
		if dto.ID == "" {
			return validation.NewError(validation.FieldError{Field: "/id", Rule: "required"})
		}
		return nil
	})

	var ackCount, nackCount atomic.Int32
	healthyDone := make(chan struct{}, 1)

	badJSON := &Message{
		EventName: "orders.created",
		Payload:   []byte(`{"id":`),
		Metadata:  map[string]string{"partition": "0", "offset": "10"},
	}
	badJSON.SetAckHandler(func() error { ackCount.Add(1); return nil })
	badJSON.SetNackHandler(func() error { nackCount.Add(1); return ErrReaderInvalidated })

	invalidDTO := &Message{
		EventName: "orders.created",
		Payload:   []byte(`{"id":""}`),
		Metadata:  map[string]string{"partition": "0", "offset": "11"},
	}
	invalidDTO.SetAckHandler(func() error { ackCount.Add(1); return nil })
	invalidDTO.SetNackHandler(func() error { nackCount.Add(1); return ErrReaderInvalidated })

	healthy := &Message{
		EventName: "orders.created",
		Payload:   []byte(`{"id":"ord-100"}`),
		Metadata:  map[string]string{"partition": "0", "offset": "12"},
	}
	healthy.SetAckHandler(func() error {
		ackCount.Add(1)
		healthyDone <- struct{}{}
		return nil
	})
	healthy.SetNackHandler(func() error { nackCount.Add(1); return ErrReaderInvalidated })

	reader := &sequenceRuntimeTestReader{
		messages: []*Message{badJSON, invalidDTO, healthy},
		closed:   make(chan struct{}),
	}
	factory := &sequenceRuntimeTestFactory{
		readers: []Reader{reader},
		policy:  TransportRetryPolicy{InitialDelay: time.Millisecond, MaxDelay: time.Millisecond, Multiplier: 1},
	}

	var mu sync.Mutex
	var failures []boot.ConsumerFailure
	runtime := NewRuntime(registry, factory, newFailureTestInvoker(t, ctrl), validator)
	runtime.SetFailureHandler(func(_ context.Context, failure boot.ConsumerFailure) boot.ConsumerFailureAction {
		// Mutate received payload and metadata to confirm defensive copies.
		if len(failure.Payload) > 0 {
			failure.Payload[0] = 'X'
		}
		if failure.Metadata != nil {
			failure.Metadata["partition"] = "mutated"
		}
		mu.Lock()
		failures = append(failures, failure)
		mu.Unlock()
		if failure.Kind == boot.ConsumerFailureDecode || failure.Kind == boot.ConsumerFailureValidation {
			return boot.ConsumerFailureAck
		}
		return boot.ConsumerFailureNack
	})

	runtime.Start(context.Background())
	t.Cleanup(func() { _ = runtime.Stop() })

	select {
	case <-healthyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for healthy message after quarantined poison messages")
	}

	if got := factory.builds.Load(); got != 1 {
		t.Fatalf("reader must not be rebuilt when poison messages are quarantined, builds=%d", got)
	}
	if ackCount.Load() != 3 || nackCount.Load() != 0 {
		t.Fatalf("acks=%d nacks=%d, want 3 and 0", ackCount.Load(), nackCount.Load())
	}
	select {
	case <-reader.closed:
		t.Fatal("reader must stay open when failure handler acknowledges poison messages")
	default:
	}

	// Verify original message payload and metadata were not mutated by the failure handler.
	if string(badJSON.Payload) != `{"id":` || badJSON.Metadata["partition"] != "0" {
		t.Fatalf("original badJSON message was mutated: payload=%q metadata=%v", badJSON.Payload, badJSON.Metadata)
	}
	if string(invalidDTO.Payload) != `{"id":""}` || invalidDTO.Metadata["partition"] != "0" {
		t.Fatalf("original invalidDTO message was mutated: payload=%q metadata=%v", invalidDTO.Payload, invalidDTO.Metadata)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(failures) != 2 {
		t.Fatalf("failures = %d, want 2", len(failures))
	}
	if failures[0].Kind != boot.ConsumerFailureDecode || failures[0].Topic != "orders.created" || failures[0].ConsecutiveFailures != 1 || failures[0].Err == nil {
		t.Fatalf("unexpected first failure: %+v", failures[0])
	}
	if failures[1].Kind != boot.ConsumerFailureValidation || failures[1].Topic != "orders.created" || failures[1].ConsecutiveFailures != 1 || failures[1].Err == nil {
		t.Fatalf("unexpected second failure (ConsecutiveFailures must reset after Ack): %+v", failures[1])
	}
	if _, ok := validation.AsError(failures[1].Err); !ok {
		t.Fatalf("validation failure error must preserve *validator.Error: %v", failures[1].Err)
	}

	gotDTOs := ctrl.Received()
	if len(gotDTOs) != 1 || gotDTOs[0].ID != "ord-100" {
		t.Fatalf("healthy message was not delivered to handler: %+v", gotDTOs)
	}
}

func TestRuntime_FailureHandlerClassifiesExecutionPanicAndTransientValidatorFailure(t *testing.T) {
	cases := []struct {
		name      string
		ctrl      *failureTestController
		validator validation.Validator
		payload   []byte
		wantKind  boot.ConsumerFailureKind
	}{
		{
			name:     "handler error",
			ctrl:     &failureTestController{err: errors.New("db write failed")},
			payload:  []byte(`{"id":"1"}`),
			wantKind: boot.ConsumerFailureExecution,
		},
		{
			name:     "handler panic",
			ctrl:     &failureTestController{panicVal: "unexpected nil pointer"},
			payload:  []byte(`{"id":"1"}`),
			wantKind: boot.ConsumerFailurePanic,
		},
		{
			name:     "nil payload decode error",
			ctrl:     &failureTestController{},
			payload:  nil,
			wantKind: boot.ConsumerFailureDecode,
		},
		{
			name: "non-validation validator processing error is execution",
			ctrl: &failureTestController{},
			validator: failureTestValidator(func(context.Context, any) error {
				return errors.New("validator backend unavailable")
			}),
			payload:  []byte(`{"id":"1"}`),
			wantKind: boot.ConsumerFailureExecution,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.Register("orders.events", (*failureTestController).HandleDTO); err != nil {
				t.Fatal(err)
			}

			observed := make(chan boot.ConsumerFailure, 1)
			signals := make(chan string, 1)
			msg := &Message{EventName: "orders.events", Payload: tc.payload}
			msg.SetAckHandler(func() error { signals <- "ack"; return nil })
			msg.SetNackHandler(func() error { signals <- "nack"; return nil })

			runtime := NewRuntime(registry, &runtimeTestFactory{reader: &runtimeTestReader{msg: msg}}, newFailureTestInvoker(t, tc.ctrl), tc.validator)
			runtime.SetFailureHandler(func(_ context.Context, failure boot.ConsumerFailure) boot.ConsumerFailureAction {
				observed <- failure
				return boot.ConsumerFailureNack
			})

			runtime.Start(context.Background())
			t.Cleanup(func() { _ = runtime.Stop() })

			if got := waitSignal(t, signals); got != "nack" {
				t.Fatalf("settlement = %q, want nack", got)
			}
			failure := <-observed
			if failure.Kind != tc.wantKind {
				t.Fatalf("failure kind = %q, want %q (err=%v)", failure.Kind, tc.wantKind, failure.Err)
			}
			if failure.Err == nil || failure.Topic != "orders.events" || failure.ConsecutiveFailures != 1 {
				t.Fatalf("unexpected failure details: %+v", failure)
			}
		})
	}
}

func TestRuntime_FailureHandlerPanicFallsBackToNack(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register("orders.events", (*failureTestController).HandleDTO); err != nil {
		t.Fatal(err)
	}

	ctrl := &failureTestController{err: errors.New("handler failed")}
	signals := make(chan string, 1)
	msg := &Message{EventName: "orders.events", Payload: []byte(`{"id":"1"}`)}
	msg.SetAckHandler(func() error { signals <- "ack"; return nil })
	msg.SetNackHandler(func() error { signals <- "nack"; return nil })

	runtime := NewRuntime(registry, &runtimeTestFactory{reader: &runtimeTestReader{msg: msg}}, newFailureTestInvoker(t, ctrl), nil)
	runtime.SetFailureHandler(func(context.Context, boot.ConsumerFailure) boot.ConsumerFailureAction {
		panic("failure handler crashed")
	})

	runtime.Start(context.Background())
	t.Cleanup(func() { _ = runtime.Stop() })

	if got := waitSignal(t, signals); got != "nack" {
		t.Fatalf("panicking failure handler must fall back to Nack, got %q", got)
	}
}

func TestRuntime_KafkaStyleRetryCountCarriesAcrossRebuildUntilQuarantined(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register("orders.events", (*failureTestController).HandleDTO); err != nil {
		t.Fatal(err)
	}

	ctrl := &failureTestController{}
	quarantined := make(chan struct{}, 1)

	makePoison := func() *Message {
		msg := &Message{EventName: "orders.events", Payload: []byte(`{bad`)}
		msg.SetNackHandler(func() error { return ErrReaderInvalidated })
		msg.SetAckHandler(func() error { quarantined <- struct{}{}; return nil })
		return msg
	}

	first := &sequenceRuntimeTestReader{messages: []*Message{makePoison()}, closed: make(chan struct{})}
	second := &sequenceRuntimeTestReader{messages: []*Message{makePoison()}, closed: make(chan struct{})}
	factory := &sequenceRuntimeTestFactory{
		readers: []Reader{first, second},
		policy:  TransportRetryPolicy{InitialDelay: time.Millisecond, MaxDelay: time.Millisecond, Multiplier: 1},
	}

	var mu sync.Mutex
	var counts []int
	runtime := NewRuntime(registry, factory, newFailureTestInvoker(t, ctrl), nil)
	runtime.waitRetry = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	runtime.SetFailureHandler(func(_ context.Context, failure boot.ConsumerFailure) boot.ConsumerFailureAction {
		mu.Lock()
		counts = append(counts, failure.ConsecutiveFailures)
		mu.Unlock()
		if failure.ConsecutiveFailures >= 2 {
			return boot.ConsumerFailureAck
		}
		return boot.ConsumerFailureNack
	})

	runtime.Start(context.Background())
	t.Cleanup(func() { _ = runtime.Stop() })

	select {
	case <-quarantined:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for poison message quarantine on second attempt")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(counts) != 2 || counts[0] != 1 || counts[1] != 2 {
		t.Fatalf("consecutive failure counts across Kafka reader rebuild = %v, want [1 2]", counts)
	}
	if got := factory.builds.Load(); got != 2 {
		t.Fatalf("builds = %d, want 2", got)
	}
}

func TestRuntime_ConsecutiveNilNackAppliesBackoffAndResetsAfterAck(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register("orders.events", (*failureTestController).HandleDTO); err != nil {
		t.Fatal(err)
	}

	ctrl := &failureTestController{}
	done := make(chan struct{}, 1)

	makeBad := func() *Message {
		msg := &Message{EventName: "orders.events", Payload: []byte(`{bad`)}
		msg.SetNackHandler(func() error { return nil })
		return msg
	}
	makeGood := func(notify bool) *Message {
		msg := &Message{EventName: "orders.events", Payload: []byte(`{"id":"ok"}`)}
		msg.SetAckHandler(func() error {
			if notify {
				done <- struct{}{}
			}
			return nil
		})
		return msg
	}

	// Sequence:
	// 1. bad (consecutive=1 -> no wait)
	// 2. bad (consecutive=2 -> wait 10ms)
	// 3. bad (consecutive=3 -> wait 20ms)
	// 4. bad (consecutive=4 -> wait 25ms, capped at MaxDelay)
	// 5. good (Ack -> resets consecutiveFailures=0 and nackDelay=10ms)
	// 6. bad (consecutive=1 -> no wait)
	// 7. bad (consecutive=2 -> wait 10ms again)
	// 8. good (notify test completion)
	reader := &sequenceRuntimeTestReader{
		messages: []*Message{
			makeBad(),
			makeBad(),
			makeBad(),
			makeBad(),
			makeGood(false),
			makeBad(),
			makeBad(),
			makeGood(true),
		},
		closed: make(chan struct{}),
	}
	factory := &sequenceRuntimeTestFactory{
		readers: []Reader{reader},
		policy: TransportRetryPolicy{
			InitialDelay: 10 * time.Millisecond,
			MaxDelay:     25 * time.Millisecond,
			Multiplier:   2,
			Jitter:       0,
		},
	}

	var mu sync.Mutex
	var delays []time.Duration
	runtime := NewRuntime(registry, factory, newFailureTestInvoker(t, ctrl), nil)
	runtime.waitRetry = func(ctx context.Context, delay time.Duration) bool {
		mu.Lock()
		delays = append(delays, delay)
		mu.Unlock()
		return ctx.Err() == nil
	}

	runtime.Start(context.Background())
	t.Cleanup(func() { _ = runtime.Stop() })

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for message sequence to finish")
	}

	mu.Lock()
	defer mu.Unlock()
	want := []time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		25 * time.Millisecond,
		10 * time.Millisecond,
	}
	if len(delays) != len(want) {
		t.Fatalf("backoff delays = %v, want %v", delays, want)
	}
	for i := range want {
		if delays[i] != want[i] {
			t.Fatalf("delay[%d] = %s, want %s (all=%v)", i, delays[i], want[i], delays)
		}
	}
}

func TestRuntime_ConsecutiveNilNackStopsCleanlyOnContextCancel(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register("orders.events", (*failureTestController).HandleDTO); err != nil {
		t.Fatal(err)
	}

	ctrl := &failureTestController{}
	makeBad := func() *Message {
		msg := &Message{EventName: "orders.events", Payload: []byte(`{bad`)}
		msg.SetNackHandler(func() error { return nil })
		return msg
	}

	reader := &sequenceRuntimeTestReader{
		messages: []*Message{makeBad(), makeBad(), makeBad()},
		closed:   make(chan struct{}),
	}
	factory := &sequenceRuntimeTestFactory{
		readers: []Reader{reader},
		policy: TransportRetryPolicy{
			InitialDelay: 50 * time.Millisecond,
			MaxDelay:     50 * time.Millisecond,
			Multiplier:   1,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	waitEntered := make(chan struct{}, 1)
	runtime := NewRuntime(registry, factory, newFailureTestInvoker(t, ctrl), nil)
	runtime.waitRetry = func(waitCtx context.Context, _ time.Duration) bool {
		select {
		case waitEntered <- struct{}{}:
		default:
		}
		<-waitCtx.Done()
		return false
	}

	runtime.Start(ctx)

	select {
	case <-waitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for consecutive Nack backoff")
	}

	cancel()

	select {
	case <-runtime.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("runtime did not stop after context cancellation during Nack backoff")
	}
	if err := runtime.Stop(); err != nil {
		t.Fatalf("unexpected stop error: %v", err)
	}
	if got := reader.reads.Load(); got != 2 {
		t.Fatalf("must not read third message after cancellation during backoff, reads=%d", got)
	}
}

func TestRuntime_FailureHandlerAckFailureRebuildsReaderWithoutResettingCount(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register("orders.events", (*failureTestController).HandleDTO); err != nil {
		t.Fatal(err)
	}

	ctrl := &failureTestController{}
	done := make(chan struct{}, 1)

	firstMsg := &Message{EventName: "orders.events", Payload: []byte(`{bad`)}
	firstMsg.SetAckHandler(func() error { return errors.New("broker commit failed") })

	secondMsg := &Message{EventName: "orders.events", Payload: []byte(`{bad`)}
	secondMsg.SetAckHandler(func() error { done <- struct{}{}; return nil })

	first := &sequenceRuntimeTestReader{messages: []*Message{firstMsg}, closed: make(chan struct{})}
	second := &sequenceRuntimeTestReader{messages: []*Message{secondMsg}, closed: make(chan struct{})}
	factory := &sequenceRuntimeTestFactory{
		readers: []Reader{first, second},
		policy:  TransportRetryPolicy{InitialDelay: time.Millisecond, MaxDelay: time.Millisecond, Multiplier: 1},
	}

	var mu sync.Mutex
	var counts []int
	runtime := NewRuntime(registry, factory, newFailureTestInvoker(t, ctrl), nil)
	runtime.waitRetry = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	runtime.SetFailureHandler(func(_ context.Context, failure boot.ConsumerFailure) boot.ConsumerFailureAction {
		mu.Lock()
		counts = append(counts, failure.ConsecutiveFailures)
		mu.Unlock()
		return boot.ConsumerFailureAck
	})

	runtime.Start(context.Background())
	t.Cleanup(func() { _ = runtime.Stop() })

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second quarantine Ack")
	}

	select {
	case <-first.closed:
	default:
		t.Fatal("reader must be closed after failed quarantine Ack")
	}
	if got := factory.builds.Load(); got != 2 {
		t.Fatalf("builds = %d, want 2", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counts) != 2 || counts[0] != 1 || counts[1] != 2 {
		t.Fatalf("consecutive failure counts = %v, want [1 2]", counts)
	}
}
