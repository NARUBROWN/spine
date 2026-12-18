package publish

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	"github.com/NARUBROWN/spine/pkg/boot"
)

type platformFactoryStub struct {
	create func(context.Context) (eventadapter.Publisher, error)
}

func (platformFactoryStub) Capabilities() eventadapter.Capabilities {
	return eventadapter.Capabilities{ContractVersion: eventadapter.ContractVersion, Publish: true}
}
func (platformFactoryStub) NewReader(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
	panic("unexpected reader")
}
func (f platformFactoryStub) NewPublisher(ctx context.Context) (eventadapter.Publisher, error) {
	return f.create(ctx)
}

type nativePublisherStub struct {
	send     func(eventadapter.Message) error
	closes   atomic.Int32
	closeErr error
}

func (p *nativePublisherStub) Publish(_ context.Context, m eventadapter.Message) error {
	return p.send(m)
}
func (p *nativePublisherStub) Close(context.Context) error { p.closes.Add(1); return p.closeErr }

func TestPlatformPublisherRetiresAfterConcurrentCallsAndRecreatesOnNextPublish(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	cause := errors.New("transport failed")
	cleanupCause := errors.New("cleanup failed")
	old := &nativePublisherStub{closeErr: cleanupCause, send: func(m eventadapter.Message) error {
		if m.EventName == "hold" {
			close(started)
			<-release
			return nil
		}
		return cause
	}}
	next := &nativePublisherStub{send: func(eventadapter.Message) error { return nil }}
	var creates atomic.Int32
	p := NewPlatformPublisher(platformFactoryStub{create: func(context.Context) (eventadapter.Publisher, error) { creates.Add(1); return next, nil }}, old)
	held := make(chan error, 1)
	go func() { held <- p.Publish(context.Background(), eventadapter.Message{EventName: "hold"}) }()
	<-started
	if err := p.Publish(context.Background(), eventadapter.Message{EventName: "fail"}); !errors.Is(err, cause) {
		t.Fatal(err)
	}
	if old.closes.Load() != 0 {
		t.Fatal("진행 중인 발행보다 먼저 자원을 정리했습니다")
	}
	if err := p.Publish(context.Background(), eventadapter.Message{EventName: "next"}); err != nil {
		t.Fatal(err)
	}
	if creates.Load() != 1 {
		t.Fatal("다음 호출에서 발행기를 한 번 재생성해야 합니다")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	close(release)
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	if err := p.Close(context.Background()); !errors.Is(err, cleanupCause) {
		t.Fatalf("이전 인스턴스의 정리 오류를 보존해야 합니다: %v", err)
	}
	if old.closes.Load() != 1 || next.closes.Load() != 1 {
		t.Fatal("각 발행기를 한 번만 정리해야 합니다")
	}
	if len(p.instances) != 0 {
		t.Fatal("정리한 native 인스턴스를 계속 보관하면 안 됩니다")
	}
}

func TestPlatformPublisherCreationWaitAndCloseHonorContexts(t *testing.T) {
	started := make(chan struct{})
	old := &nativePublisherStub{send: func(eventadapter.Message) error { return errors.New("failed") }}
	p := NewPlatformPublisher(platformFactoryStub{create: func(ctx context.Context) (eventadapter.Publisher, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}, old)
	_ = p.Publish(context.Background(), eventadapter.Message{})
	done := make(chan error, 1)
	go func() { done <- p.Publish(context.Background(), eventadapter.Message{}) }()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Publish(ctx, eventadapter.Message{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("생성 대기는 호출 context를 따라야 합니다: %v", err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("종료가 진행 중인 생성을 취소하지 않았습니다: %v", err)
	}
}

func TestPlatformPublisherFactoryPanicDoesNotBlockClose(t *testing.T) {
	old := &nativePublisherStub{send: func(eventadapter.Message) error { return errors.New("failed") }}
	p := NewPlatformPublisher(platformFactoryStub{create: func(context.Context) (eventadapter.Publisher, error) { panic("factory failed") }}, old)
	_ = p.Publish(context.Background(), eventadapter.Message{})
	if err := p.Publish(context.Background(), eventadapter.Message{}); err == nil {
		t.Fatal("factory 패닉을 오류로 반환해야 합니다")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatalf("실패한 생성이 Close를 막았습니다: %v", err)
	}
}

func TestPlatformPublisherCleanupHistoryUsesConfiguredBounds(t *testing.T) {
	first, last := errors.New("old cleanup"), errors.New("recent cleanup")
	old := &nativePublisherStub{closeErr: first, send: func(eventadapter.Message) error { return errors.New("send failed") }}
	next := &nativePublisherStub{closeErr: last, send: func(eventadapter.Message) error { return nil }}
	p := NewPlatformPublisher(platformFactoryStub{create: func(context.Context) (eventadapter.Publisher, error) { return next, nil }}, old, boot.CleanupErrorHistoryOptions{MaxEntries: 1})
	retired := p.current
	_ = p.Publish(context.Background(), eventadapter.Message{})
	<-retired.done
	if err := p.Publish(context.Background(), eventadapter.Message{}); err != nil {
		t.Fatal(err)
	}
	got := p.Close(context.Background())
	if errors.Is(got, first) || !errors.Is(got, last) {
		t.Fatal(got)
	}
	if p.Close(context.Background()) != got {
		t.Fatal("Close result changed")
	}
}

func TestPlatformPublisherNonTransportErrorsDoNotRetireHealthyPublisher(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		sentinel error
	}{
		{
			name:     "wrapped_message_rejected",
			err:      fmt.Errorf("oversized payload: %w", eventadapter.ErrMessageRejected),
			sentinel: eventadapter.ErrMessageRejected,
		},
		{
			name:     "direct_message_rejected",
			err:      eventadapter.ErrMessageRejected,
			sentinel: eventadapter.ErrMessageRejected,
		},
		{
			name:     "wrapped_unsupported_capability",
			err:      fmt.Errorf("message headers unsupported: %w", eventadapter.ErrUnsupportedCapability),
			sentinel: eventadapter.ErrUnsupportedCapability,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var sends atomic.Int32
			native := &nativePublisherStub{send: func(m eventadapter.Message) error {
				sends.Add(1)
				switch m.EventName {
				case "hold":
					close(started)
					<-release
					return nil
				case "reject":
					return tt.err
				default:
					return nil
				}
			}}
			var creates atomic.Int32
			p := NewPlatformPublisher(platformFactoryStub{create: func(context.Context) (eventadapter.Publisher, error) {
				creates.Add(1)
				return &nativePublisherStub{send: func(eventadapter.Message) error { return nil }}, nil
			}}, native)
			initial := p.current

			held := make(chan error, 1)
			go func() { held <- p.Publish(context.Background(), eventadapter.Message{EventName: "hold"}) }()
			<-started

			for range 5 {
				if err := p.Publish(context.Background(), eventadapter.Message{EventName: "reject"}); !errors.Is(err, tt.sentinel) {
					t.Fatalf("expected error matching %v, got %v", tt.sentinel, err)
				}
			}

			// Concurrent healthy publishes must continue using the same native publisher without blocking.
			const concurrentHealthy = 8
			var wg sync.WaitGroup
			errs := make(chan error, concurrentHealthy)
			for range concurrentHealthy {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs <- p.Publish(context.Background(), eventadapter.Message{EventName: "ok"})
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("concurrent healthy publish failed: %v", err)
				}
			}

			p.mu.Lock()
			current := p.current
			retired := initial.retired
			p.mu.Unlock()
			if current != initial || retired {
				t.Fatalf("healthy publisher was unexpectedly retired: currentSame=%v retired=%v", current == initial, retired)
			}
			if creates.Load() != 0 {
				t.Fatalf("factory.NewPublisher called %d times, want 0", creates.Load())
			}
			if native.closes.Load() != 0 {
				t.Fatalf("native publisher closed %d times before Close, want 0", native.closes.Load())
			}

			close(release)
			if err := <-held; err != nil {
				t.Fatalf("in-flight healthy publish failed: %v", err)
			}
			if native.closes.Load() != 0 {
				t.Fatalf("native publisher closed after in-flight publish finished: %d", native.closes.Load())
			}
			if err := p.Close(context.Background()); err != nil {
				t.Fatalf("Close failed: %v", err)
			}
			if native.closes.Load() != 1 || creates.Load() != 0 {
				t.Fatalf("closes=%d creates=%d, want 1 and 0", native.closes.Load(), creates.Load())
			}
			if sends.Load() != int32(1+5+concurrentHealthy) {
				t.Fatalf("sends=%d, want %d", sends.Load(), 1+5+concurrentHealthy)
			}
		})
	}
}

func TestPlatformPublisherRetiresOnInvalidStateAdapterAndPanic(t *testing.T) {
	tests := []struct {
		name      string
		cause     error
		wantPanic bool
	}{
		{name: "invalid_state", cause: fmt.Errorf("closed: %w", eventadapter.ErrInvalidState)},
		{name: "invalid_adapter", cause: fmt.Errorf("bad config: %w", eventadapter.ErrInvalidAdapter)},
		{name: "panic", wantPanic: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			old := &nativePublisherStub{send: func(m eventadapter.Message) error {
				if m.EventName == "hold" {
					close(started)
					<-release
					return nil
				}
				if tt.wantPanic {
					panic("native publish panicked")
				}
				return tt.cause
			}}
			next := &nativePublisherStub{send: func(eventadapter.Message) error { return nil }}
			var creates atomic.Int32
			p := NewPlatformPublisher(platformFactoryStub{create: func(context.Context) (eventadapter.Publisher, error) {
				creates.Add(1)
				return next, nil
			}}, old)
			initial := p.current

			held := make(chan error, 1)
			go func() { held <- p.Publish(context.Background(), eventadapter.Message{EventName: "hold"}) }()
			<-started

			if tt.wantPanic {
				var recovered any
				func() {
					defer func() { recovered = recover() }()
					_ = p.Publish(context.Background(), eventadapter.Message{EventName: "fail"})
				}()
				if recovered == nil {
					t.Fatal("expected panic from native.Publish")
				}
			} else {
				if err := p.Publish(context.Background(), eventadapter.Message{EventName: "fail"}); !errors.Is(err, tt.cause) {
					t.Fatalf("got %v, want %v", err, tt.cause)
				}
			}

			if old.closes.Load() != 0 {
				t.Fatal("retired publisher closed before concurrent in-flight publish completed")
			}
			if err := p.Publish(context.Background(), eventadapter.Message{EventName: "next"}); err != nil {
				t.Fatalf("recreated publish failed: %v", err)
			}
			if creates.Load() != 1 {
				t.Fatalf("creates=%d, want 1", creates.Load())
			}

			close(release)
			if err := <-held; err != nil {
				t.Fatalf("in-flight publish failed: %v", err)
			}
			<-initial.done
			if old.closes.Load() != 1 {
				t.Fatalf("old closes=%d, want 1", old.closes.Load())
			}
			if err := p.Close(context.Background()); err != nil {
				t.Fatalf("Close failed: %v", err)
			}
			if next.closes.Load() != 1 {
				t.Fatalf("next closes=%d, want 1", next.closes.Load())
			}
		})
	}
}

func TestPlatformPublisherTransientFactoryFailurePropagatesWithoutStorm(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	dialErr := errors.New("broker dial failed")
	old := &nativePublisherStub{send: func(eventadapter.Message) error { return errors.New("transport failed") }}
	next := &nativePublisherStub{send: func(eventadapter.Message) error { return nil }}

	var failCreate atomic.Bool
	failCreate.Store(true)
	var creates atomic.Int32
	p := NewPlatformPublisher(platformFactoryStub{create: func(context.Context) (eventadapter.Publisher, error) {
		attempt := creates.Add(1)
		if attempt == 1 {
			close(started)
			<-release
		}
		if failCreate.Load() {
			return nil, dialErr
		}
		return next, nil
	}}, old)

	// Retire the initial publisher.
	if err := p.Publish(context.Background(), eventadapter.Message{}); err == nil {
		t.Fatal("expected transport failure")
	}

	const waiters = 16
	errs := make(chan error, waiters+1)
	var wg sync.WaitGroup
	var launched sync.WaitGroup
	launched.Add(waiters)

	// Start the first caller that triggers factory.NewPublisher.
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- p.Publish(context.Background(), eventadapter.Message{})
	}()
	<-started

	// Queue concurrent callers waiting on the same creation attempt.
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			launched.Done()
			errs <- p.Publish(context.Background(), eventadapter.Message{})
		}()
	}

	launched.Wait()
	// Give queued goroutines a brief moment to park on the in-flight creation channel.
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if !errors.Is(err, dialErr) {
			t.Fatalf("expected %v, got %v", dialErr, err)
		}
	}
	failedCreates := creates.Load()
	if failedCreates >= waiters {
		t.Fatalf("expected transient failure not to trigger a creation storm, creates=%d waiters=%d", failedCreates, waiters)
	}

	// A subsequent publish after the transient failure must retry cleanly and succeed.
	failCreate.Store(false)
	if err := p.Publish(context.Background(), eventadapter.Message{}); err != nil {
		t.Fatalf("subsequent publish should recover: %v", err)
	}
	if creates.Load() != failedCreates+1 {
		t.Fatalf("creates=%d, want %d", creates.Load(), failedCreates+1)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if old.closes.Load() != 1 || next.closes.Load() != 1 {
		t.Fatalf("old closes=%d next closes=%d, want 1 and 1", old.closes.Load(), next.closes.Load())
	}
}

func TestPlatformPublisherCreatorCancellationAllowsWaiterToSucceed(t *testing.T) {
	started := make(chan struct{})
	old := &nativePublisherStub{send: func(eventadapter.Message) error { return errors.New("transport failed") }}
	next := &nativePublisherStub{send: func(eventadapter.Message) error { return nil }}

	var creates atomic.Int32
	p := NewPlatformPublisher(platformFactoryStub{create: func(ctx context.Context) (eventadapter.Publisher, error) {
		if creates.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return next, nil
	}}, old)

	_ = p.Publish(context.Background(), eventadapter.Message{})

	creatorCtx, cancelCreator := context.WithCancel(context.Background())
	creatorErr := make(chan error, 1)
	go func() { creatorErr <- p.Publish(creatorCtx, eventadapter.Message{}) }()
	<-started

	waiterErr := make(chan error, 1)
	go func() { waiterErr <- p.Publish(context.Background(), eventadapter.Message{}) }()
	time.Sleep(10 * time.Millisecond)

	cancelCreator()
	if err := <-creatorErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("creator got %v, want context.Canceled", err)
	}
	if err := <-waiterErr; err != nil {
		t.Fatalf("healthy waiter should retry after creator cancel, got %v", err)
	}
	if creates.Load() != 2 {
		t.Fatalf("creates=%d, want 2", creates.Load())
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestPlatformPublisherHighConcurrencyMixedLifecycleRace(t *testing.T) {
	var created, closed atomic.Int32
	newStub := func() eventadapter.Publisher {
		created.Add(1)
		return &nativePublisherStub{
			send: func(m eventadapter.Message) error {
				switch m.EventName {
				case "reject":
					return fmt.Errorf("invalid destination: %w", eventadapter.ErrMessageRejected)
				case "unsupported":
					return fmt.Errorf("unsupported option: %w", eventadapter.ErrUnsupportedCapability)
				case "transport":
					return errors.New("broken pipe")
				case "panic":
					panic("unexpected broker panic")
				default:
					return nil
				}
			},
			closeErr: nil,
		}
	}

	// Track closes across every native instance created.
	var mu sync.Mutex
	var stubs []*nativePublisherStub
	makeNative := func() eventadapter.Publisher {
		s := newStub().(*nativePublisherStub)
		mu.Lock()
		stubs = append(stubs, s)
		mu.Unlock()
		return s
	}

	p := NewPlatformPublisher(platformFactoryStub{create: func(ctx context.Context) (eventadapter.Publisher, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return makeNative(), nil
	}}, makeNative())

	const workers = 16
	const iterations = 60
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				kind := "ok"
				switch (id + i) % 10 {
				case 0, 1, 2:
					kind = "reject"
				case 3:
					kind = "unsupported"
				case 4:
					if i%6 == 0 {
						kind = "transport"
					}
				case 5:
					if i%12 == 0 {
						kind = "panic"
					}
				}
				func() {
					defer func() {
						if r := recover(); r != nil && kind != "panic" {
							t.Errorf("unexpected panic for %s: %v", kind, r)
						}
					}()
					_ = p.Publish(context.Background(), eventadapter.Message{EventName: kind})
				}()
			}
		}(w)
	}

	// Let concurrent work run, then close while workers are active or finishing.
	time.Sleep(5 * time.Millisecond)
	closeErr := make(chan error, 1)
	go func() { closeErr <- p.Close(context.Background()) }()

	wg.Wait()
	if err := <-closeErr; err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	mu.Lock()
	for idx, stub := range stubs {
		if stub.closes.Load() != 1 {
			t.Errorf("stub[%d] closed %d times, want 1", idx, stub.closes.Load())
		}
		closed.Add(stub.closes.Load())
	}
	mu.Unlock()

	if created.Load() != closed.Load() {
		t.Fatalf("created=%d closed=%d", created.Load(), closed.Load())
	}
	p.mu.Lock()
	retained := len(p.instances)
	p.mu.Unlock()
	if retained != 0 {
		t.Fatalf("retained instances=%d, want 0", retained)
	}
}
