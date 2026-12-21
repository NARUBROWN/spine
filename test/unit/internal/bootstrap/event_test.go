package bootstrap

import (
	"context"
	"errors"
	"github.com/NARUBROWN/spine/core"
	publicPublish "github.com/NARUBROWN/spine/pkg/event/publish"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	"github.com/NARUBROWN/spine/internal/event/consumer"
	"github.com/NARUBROWN/spine/pkg/boot"
)

type eventFactoryStub struct {
	consume, publish bool
	reader           func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error)
	publisher        func(context.Context) (eventadapter.Publisher, error)
}

func (f eventFactoryStub) Capabilities() eventadapter.Capabilities {
	return eventadapter.Capabilities{ContractVersion: eventadapter.ContractVersion, Consume: f.consume, Publish: f.publish}
}
func (f eventFactoryStub) NewReader(ctx context.Context, sub eventadapter.Subscription) (eventadapter.Reader, error) {
	if f.reader == nil {
		return nil, errors.New("unexpected reader initialization")
	}
	return f.reader(ctx, sub)
}
func (f eventFactoryStub) NewPublisher(ctx context.Context) (eventadapter.Publisher, error) {
	if f.publisher == nil {
		return nil, errors.New("unexpected publisher initialization")
	}
	return f.publisher(ctx)
}

type eventReaderStub struct {
	reads, closes atomic.Int32
	closeErr      error
	started       chan struct{}
}

func (r *eventReaderStub) Read(ctx context.Context) (eventadapter.Delivery, error) {
	r.reads.Add(1)
	if r.started != nil {
		close(r.started)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (r *eventReaderStub) Close(context.Context) error { r.closes.Add(1); return r.closeErr }

type eventPublisherStub struct {
	closes   atomic.Int32
	closeErr error
}

func (*eventPublisherStub) Publish(context.Context, eventadapter.Message) error { return nil }
func (p *eventPublisherStub) Close(context.Context) error                       { p.closes.Add(1); return p.closeErr }

func eventConfig(factory eventadapter.Factory) Config {
	registry := consumer.NewRegistry()
	if err := registry.Register("orders", (*testController).Consume); err != nil {
		panic(err)
	}
	return Config{Constructors: []any{func() *testController { return &testController{} }}, ConsumerRegistry: registry, EventAdapters: []EventAdapterBinding{{Name: "events", Factory: factory, Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: 1}}}}}
}

func TestPrepareRetainsReaderWithoutReadingAndCloseReportsErrors(t *testing.T) {
	cause := errors.New("reader close failed")
	r := &eventReaderStub{closeErr: cause}
	p := &eventPublisherStub{}
	var builds atomic.Int32
	factory := eventFactoryStub{consume: true, publish: true, reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
		builds.Add(1)
		return r, nil
	}, publisher: func(context.Context) (eventadapter.Publisher, error) { return p, nil }}
	prepared, err := Prepare(context.Background(), eventConfig(factory))
	if err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 || r.reads.Load() != 0 || r.closes.Load() != 0 {
		t.Fatal("Prepare가 reader를 읽거나 재생성했습니다")
	}
	err = prepared.Close(context.Background())
	if !errors.Is(err, cause) {
		t.Fatalf("reader 정리 오류가 사라졌습니다: %v", err)
	}
	if r.closes.Load() != 1 || p.closes.Load() != 1 {
		t.Fatalf("자원 정리 횟수가 다릅니다: reader=%d publisher=%d", r.closes.Load(), p.closes.Load())
	}
	if again := prepared.Close(context.Background()); again != err {
		t.Fatal("종료 결과가 보존되지 않았습니다")
	}
}

func TestRunReusesPreparedReader(t *testing.T) {
	r := &eventReaderStub{started: make(chan struct{})}
	var builds atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	factory := eventFactoryStub{consume: true, reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
		builds.Add(1)
		return r, nil
	}}
	done := make(chan error, 1)
	go func() { done <- RunContext(ctx, eventConfig(factory)) }()
	select {
	case <-r.started:
		cancel()
	case <-ctx.Done():
		t.Fatal("prepared reader did not start")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 || r.reads.Load() != 1 || r.closes.Load() != 1 {
		t.Fatalf("준비한 reader를 한 번 사용하고 닫아야 합니다: build=%d read=%d close=%d", builds.Load(), r.reads.Load(), r.closes.Load())
	}
}

func TestPrepareRejectsNilEventResourcesAndCleansPartialPublisher(t *testing.T) {
	cause := errors.New("publisher init failed")
	p := &eventPublisherStub{}
	config := Config{EventAdapters: []EventAdapterBinding{{Name: "events", Factory: eventFactoryStub{publish: true, publisher: func(context.Context) (eventadapter.Publisher, error) { return p, cause }}}}}
	if result, err := Prepare(context.Background(), config); result != nil || !errors.Is(err, cause) || p.closes.Load() != 1 {
		t.Fatalf("부분 publisher 자원을 정리하지 않았습니다: %v", err)
	}
	config = eventConfig(eventFactoryStub{consume: true, reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
		return (*eventReaderStub)(nil), nil
	}})
	if result, err := Prepare(context.Background(), config); result != nil || !errors.Is(err, eventadapter.ErrInvalidAdapter) {
		t.Fatalf("typed nil reader를 거부해야 합니다: %v", err)
	}
	config = Config{EventAdapters: []EventAdapterBinding{{Name: "events", Factory: eventFactoryStub{publish: true, publisher: func(context.Context) (eventadapter.Publisher, error) { return (*eventPublisherStub)(nil), nil }}}}}
	if result, err := Prepare(context.Background(), config); result != nil || !errors.Is(err, eventadapter.ErrInvalidAdapter) {
		t.Fatalf("typed nil publisher를 거부해야 합니다: %v", err)
	}
}

func TestEventPreflightHasNoConstructionSideEffects(t *testing.T) {
	factory := eventFactoryStub{consume: true, publish: true}
	if err := Validate(eventConfig(factory)); err != nil {
		t.Fatal(err)
	}
	for _, bindings := range [][]EventAdapterBinding{
		{{Name: "events", Factory: nil}},
		{{Name: "", Factory: factory}},
		{{Name: "same", Factory: factory}, {Name: "same", Factory: factory}},
		{{Name: "events", Factory: factory, Options: boot.EventOptions{SettlementTimeout: -time.Second}}},
		{{Name: "events", Factory: factory, Options: boot.EventOptions{PublisherErrorHistory: boot.CleanupErrorHistoryOptions{MaxEntries: -1}}}},
		{{Name: "events", Factory: factory, Options: boot.EventOptions{ConsumerErrorHistory: boot.CleanupErrorHistoryOptions{MaxAge: -time.Second}}}},
		{{Name: "events", Factory: factory, Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: -1}}}},
	} {
		if err := Validate(Config{EventAdapters: bindings}); err == nil {
			t.Fatalf("잘못된 이벤트 구성이 통과했습니다: %+v", bindings)
		}
	}
}

func TestApplicationCloseCancelsPublisherReconnection(t *testing.T) {
	failed := &reconnectPublisher{}
	entered := make(chan struct{})
	var publisher publicPublish.Publisher
	config := Config{
		EventAdapters: []EventAdapterBinding{{Name: "events", Factory: eventFactoryStub{publish: true, publisher: func(ctx context.Context) (eventadapter.Publisher, error) {
			if failed.creates.Add(1) == 1 {
				return failed, nil
			}
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}}}},
		ShutdownHooks: []any{func(context.Context, publicPublish.Publisher) error { return nil }},
		CustomTransports: []core.CustomTransport{callbackTransport{init: func(c core.Container) error {
			value, err := c.Resolve(reflect.TypeFor[publicPublish.Publisher]())
			if err == nil {
				publisher = value.(publicPublish.Publisher)
			}
			return err
		}}},
	}
	app, err := Prepare(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	if err := publisher.Event(t.Context(), "orders", nil); err == nil {
		t.Fatal("expected initial failure")
	}
	done := make(chan error, 1)
	go func() { done <- publisher.Event(context.Background(), "orders", nil) }()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type reconnectPublisher struct{ creates atomic.Int32 }

func (*reconnectPublisher) Publish(context.Context, eventadapter.Message) error {
	return errors.New("connection lost")
}
func (*reconnectPublisher) Close(context.Context) error { return nil }

func TestPublisherProviderIsReservedWithoutRunningConstructors(t *testing.T) {
	for _, typed := range []bool{false, true} {
		err := Validate(Config{TypedComponents: typed, Constructors: []any{func() publicPublish.Publisher { t.Error("preflight executed a provider"); return nil }}})
		if err == nil || !strings.Contains(err.Error(), "EVENT_PUBLISHER_RESERVED") {
			t.Fatal(err)
		}
	}
}

type bootstrapFailureDTO struct {
	ID string `json:"id"`
}

type bootstrapFailureController struct {
	handled chan bootstrapFailureDTO
}

func (c *bootstrapFailureController) ConsumeDTO(dto bootstrapFailureDTO) error {
	c.handled <- dto
	return nil
}

type stubDelivery struct {
	msg  eventadapter.Message
	ack  func(context.Context) error
	nack func(context.Context) error
}

func (d stubDelivery) Message() eventadapter.Message  { return d.msg }
func (d stubDelivery) Ack(ctx context.Context) error  { return d.ack(ctx) }
func (d stubDelivery) Nack(ctx context.Context) error { return d.nack(ctx) }

type deliverySequenceReader struct {
	deliveries []eventadapter.Delivery
	reads      atomic.Int32
	closes     atomic.Int32
}

func (r *deliverySequenceReader) Read(ctx context.Context) (eventadapter.Delivery, error) {
	idx := int(r.reads.Add(1)) - 1
	if idx < len(r.deliveries) {
		return r.deliveries[idx], nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *deliverySequenceReader) Close(context.Context) error {
	r.closes.Add(1)
	return nil
}

func TestConsumerFailureHandlerWiresThroughValidatePrepareAndRun(t *testing.T) {
	registry := consumer.NewRegistry()
	if err := registry.Register("orders", (*bootstrapFailureController).ConsumeDTO); err != nil {
		t.Fatal(err)
	}
	ctrl := &bootstrapFailureController{handled: make(chan bootstrapFailureDTO, 1)}

	var acks, nacks, builds atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	poison := stubDelivery{
		msg:  eventadapter.Message{EventName: "orders", Payload: []byte(`{invalid`), Metadata: map[string]string{"id": "bad"}},
		ack:  func(context.Context) error { acks.Add(1); return nil },
		nack: func(context.Context) error { nacks.Add(1); return eventadapter.ErrReaderInvalidated },
	}
	healthy := stubDelivery{
		msg: eventadapter.Message{EventName: "orders", Payload: []byte(`{"id":"ok-1"}`)},
		ack: func(context.Context) error {
			acks.Add(1)
			cancel()
			return nil
		},
		nack: func(context.Context) error { nacks.Add(1); return eventadapter.ErrReaderInvalidated },
	}
	reader := &deliverySequenceReader{deliveries: []eventadapter.Delivery{poison, healthy}}
	factory := eventFactoryStub{
		consume: true,
		reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
			builds.Add(1)
			return reader, nil
		},
	}

	failures := make(chan boot.ConsumerFailure, 1)
	config := Config{
		Constructors:     []any{func() *bootstrapFailureController { return ctrl }},
		ConsumerRegistry: registry,
		EventAdapters: []EventAdapterBinding{{
			Name:    "events",
			Factory: factory,
			Options: boot.EventOptions{
				ConsumerRetry: boot.ConsumerRetryOptions{MaxAttempts: 1},
				ConsumerFailureHandler: func(_ context.Context, failure boot.ConsumerFailure) boot.ConsumerFailureAction {
					failures <- failure
					if failure.Kind == boot.ConsumerFailureDecode {
						return boot.ConsumerFailureAck
					}
					return boot.ConsumerFailureNack
				},
			},
		}},
	}

	if err := Validate(config); err != nil {
		t.Fatalf("Validate failed with ConsumerFailureHandler configured: %v", err)
	}

	if err := RunContext(ctx, config); err != nil {
		t.Fatalf("RunContext failed: %v", err)
	}

	select {
	case failure := <-failures:
		if failure.Kind != boot.ConsumerFailureDecode || failure.Topic != "orders" || failure.ConsecutiveFailures != 1 {
			t.Fatalf("unexpected failure payload: %+v", failure)
		}
		if string(failure.Payload) != `{invalid` || failure.Metadata["id"] != "bad" {
			t.Fatalf("unexpected failure message copy: payload=%q metadata=%v", failure.Payload, failure.Metadata)
		}
	default:
		t.Fatal("ConsumerFailureHandler was not invoked")
	}

	select {
	case dto := <-ctrl.handled:
		if dto.ID != "ok-1" {
			t.Fatalf("handled dto = %+v, want ok-1", dto)
		}
	default:
		t.Fatal("healthy message after quarantined poison message was not handled")
	}

	if builds.Load() != 1 || acks.Load() != 2 || nacks.Load() != 0 {
		t.Fatalf("builds=%d acks=%d nacks=%d, want 1, 2, 0", builds.Load(), acks.Load(), nacks.Load())
	}
}

type destinationSourceFactoryStub struct {
	eventFactoryStub
	destinations []string
}

func (f destinationSourceFactoryStub) PublishDestinations() []string {
	return f.destinations
}

type recordingEventPublisher struct {
	messages chan eventadapter.Message
	closes   atomic.Int32
}

func (p *recordingEventPublisher) Publish(_ context.Context, m eventadapter.Message) error {
	p.messages <- m
	return nil
}

func (p *recordingEventPublisher) Close(context.Context) error {
	p.closes.Add(1)
	return nil
}

func TestEventPreflightValidatesPublishDestinations(t *testing.T) {
	publishFactory := eventFactoryStub{publish: true}
	consumeOnlyFactory := eventFactoryStub{consume: true}

	if err := Validate(Config{EventAdapters: []EventAdapterBinding{
		{Name: "kafka", Factory: publishFactory, Options: boot.EventOptions{PublishDestinations: []string{"order.created", "order.completed"}}},
	}}); err != nil {
		t.Fatalf("valid publish destinations rejected: %v", err)
	}

	cases := []struct {
		name     string
		bindings []EventAdapterBinding
		wantCode string
	}{
		{
			name: "blank destination",
			bindings: []EventAdapterBinding{
				{Name: "kafka", Factory: publishFactory, Options: boot.EventOptions{PublishDestinations: []string{"order.created", " "}}},
			},
			wantCode: "EVENT_PUBLISH_DESTINATION_INVALID",
		},
		{
			name: "duplicate destination",
			bindings: []EventAdapterBinding{
				{Name: "kafka", Factory: publishFactory, Options: boot.EventOptions{PublishDestinations: []string{"order.created", "order.created"}}},
			},
			wantCode: "EVENT_PUBLISH_DESTINATION_DUPLICATE",
		},
		{
			name: "consume only adapter",
			bindings: []EventAdapterBinding{
				{Name: "consumer", Factory: consumeOnlyFactory, Options: boot.EventOptions{PublishDestinations: []string{"order.created"}}},
			},
			wantCode: "EVENT_PUBLISH_DESTINATIONS_UNSUPPORTED",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(Config{EventAdapters: tc.bindings})
			if err == nil || !strings.Contains(err.Error(), tc.wantCode) {
				t.Fatalf("Validate err = %v, want code %s", err, tc.wantCode)
			}
		})
	}
}

func TestPrepareWiresDestinationSourceAndExplicitPublishDestinations(t *testing.T) {
	kafkaPub := &recordingEventPublisher{messages: make(chan eventadapter.Message, 4)}
	rabbitPub := &recordingEventPublisher{messages: make(chan eventadapter.Message, 4)}
	var publisher publicPublish.Publisher

	config := Config{
		EventAdapters: []EventAdapterBinding{
			{
				Name: "kafka",
				Factory: destinationSourceFactoryStub{
					eventFactoryStub: eventFactoryStub{
						publish:   true,
						publisher: func(context.Context) (eventadapter.Publisher, error) { return kafkaPub, nil },
					},
					destinations: []string{"order.created"},
				},
			},
			{
				Name: "rabbitmq",
				Factory: destinationSourceFactoryStub{
					eventFactoryStub: eventFactoryStub{
						publish:   true,
						publisher: func(context.Context) (eventadapter.Publisher, error) { return rabbitPub, nil },
					},
					destinations: []string{"ignored.from.source"},
				},
				// Explicit PublishDestinations takes precedence over DestinationSource.
				Options: boot.EventOptions{PublishDestinations: []string{"stock.created"}},
			},
		},
		CustomTransports: []core.CustomTransport{callbackTransport{init: func(c core.Container) error {
			value, err := c.Resolve(reflect.TypeFor[publicPublish.Publisher]())
			if err == nil {
				publisher = value.(publicPublish.Publisher)
			}
			return err
		}}},
	}

	app, err := Prepare(t.Context(), config)
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	t.Cleanup(func() {
		if err := app.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	if err := publisher.Event(t.Context(), "order.created", publicPublish.Fields{"id": 1}); err != nil {
		t.Fatalf("order.created publish failed: %v", err)
	}
	if err := publisher.Event(t.Context(), "stock.created", publicPublish.Fields{"id": 2}); err != nil {
		t.Fatalf("stock.created publish failed: %v", err)
	}
	if err := publisher.Event(t.Context(), "ignored.from.source", nil); !errors.Is(err, publicPublish.ErrDestinationUnrouted) {
		t.Fatalf("overridden source destination err = %v, want ErrDestinationUnrouted", err)
	}
	if err := publisher.Event(t.Context(), "order.created", nil, publicPublish.WithAdapters("rabbitmq")); !errors.Is(err, publicPublish.ErrDestinationUnrouted) {
		t.Fatalf("mismatched adapter err = %v, want ErrDestinationUnrouted", err)
	}

	if len(kafkaPub.messages) != 1 || len(rabbitPub.messages) != 1 {
		t.Fatalf("unexpected delivery counts: kafka=%d rabbitmq=%d", len(kafkaPub.messages), len(rabbitPub.messages))
	}
	if msg := <-kafkaPub.messages; msg.EventName != "order.created" {
		t.Fatalf("kafka message = %q, want order.created", msg.EventName)
	}
	if msg := <-rabbitPub.messages; msg.EventName != "stock.created" {
		t.Fatalf("rabbitmq message = %q, want stock.created", msg.EventName)
	}
}
