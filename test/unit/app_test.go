package spine

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/interceptor/cors"
	"github.com/NARUBROWN/spine/pkg/boot"
	"github.com/NARUBROWN/spine/pkg/constructor"
	"github.com/NARUBROWN/spine/pkg/event/publish"
	contextapi "github.com/NARUBROWN/spine/pkg/spine"
)

type appTestInterceptor struct{}

func (*appTestInterceptor) PreHandle(contextapi.Ctx, core.HandlerMeta) error { return nil }
func (*appTestInterceptor) PostHandle(contextapi.Ctx, core.HandlerMeta)      {}
func (*appTestInterceptor) BeforeResponse(contextapi.Ctx, core.HandlerMeta, error) error {
	return nil
}

func TestAppValidateRejectsNilRouteHandler(t *testing.T) {
	application := New()
	application.Route(http.MethodGet, "/nil", nil)

	err := application.Validate(boot.Options{HTTP: &boot.HTTPOptions{}})
	configErr, ok := err.(*boot.ConfigError)
	if !ok {
		t.Fatalf("Validate error = %T, want *boot.ConfigError", err)
	}
	if len(configErr.Issues) != 1 || configErr.Issues[0].Path != "Routes[0].Handler" {
		t.Fatalf("unexpected validation issues: %+v", configErr.Issues)
	}
}
func (*appTestInterceptor) AfterCompletion(contextapi.Ctx, core.HandlerMeta, error) {
}

func TestAppInterceptorDefaultsToAllTransportsAndSupportsExplicitScope(t *testing.T) {
	application := New().(*app)
	all := &appTestInterceptor{}
	httpOnly := &appTestInterceptor{}
	wsOnly := &appTestInterceptor{}

	application.Interceptor(all)
	application.InterceptorFor(boot.InterceptorHTTP, httpOnly)
	application.InterceptorFor(boot.InterceptorWebSocket, wsOnly)

	want := []boot.InterceptorScope{boot.InterceptorAll, boot.InterceptorHTTP, boot.InterceptorWebSocket}
	if len(application.interceptors) != len(want) {
		t.Fatalf("interceptor bindings = %d, want %d", len(application.interceptors), len(want))
	}
	for i, scope := range want {
		if application.interceptors[i].Scope != scope {
			t.Fatalf("binding[%d] scope = %d, want %d", i, application.interceptors[i].Scope, scope)
		}
	}
}

func TestAppValidateAggregatesWebSocketConfigurationIssues(t *testing.T) {
	application := New()
	err := application.Validate(boot.Options{HTTP: &boot.HTTPOptions{WebSocket: boot.WebSocketOptions{
		MaxConnections:    -2,
		TrustedProxyCIDRs: []string{"not-a-cidr"},
	}}})
	configErr, ok := err.(*boot.ConfigError)
	if !ok {
		t.Fatalf("Validate error = %T, want *boot.ConfigError", err)
	}
	if len(configErr.Issues) != 2 {
		t.Fatalf("issues = %d, want 2: %v", len(configErr.Issues), configErr.Issues)
	}
}

func TestEventCleanupHistoryOptionsRemainIndependent(t *testing.T) {
	application := New(WithEventAdapter("events", nil,
		WithEventPublisherErrorHistory(boot.CleanupErrorHistoryOptions{MaxEntries: 3}),
		WithEventConsumerErrorHistory(boot.CleanupErrorHistoryOptions{MaxEntries: 7}))).(*app)
	options := application.eventAdapters[0].Options
	if options.PublisherErrorHistory.MaxEntries != 3 || options.ConsumerErrorHistory.MaxEntries != 7 {
		t.Fatal(options)
	}
}

type appEventFactoryStub struct{}

func (appEventFactoryStub) Capabilities() eventadapter.Capabilities {
	return eventadapter.Capabilities{ContractVersion: eventadapter.ContractVersion, Consume: true}
}
func (appEventFactoryStub) NewReader(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
	return nil, nil
}
func (appEventFactoryStub) NewPublisher(context.Context) (eventadapter.Publisher, error) {
	return nil, nil
}

func TestWithEventConsumerFailureHandlerConfiguresAdapterOptionAndValidates(t *testing.T) {
	called := false
	application := New(WithEventAdapter("events", appEventFactoryStub{},
		WithEventConsumerFailureHandler(func(context.Context, boot.ConsumerFailure) boot.ConsumerFailureAction {
			called = true
			return boot.ConsumerFailureAck
		}),
	)).(*app)

	handler := application.eventAdapters[0].Options.ConsumerFailureHandler
	if handler == nil {
		t.Fatal("ConsumerFailureHandler was not stored in EventOptions")
	}
	if action := handler(context.Background(), boot.ConsumerFailure{Kind: boot.ConsumerFailureDecode}); action != boot.ConsumerFailureAck || !called {
		t.Fatalf("unexpected handler invocation result: action=%v called=%v", action, called)
	}
	if err := application.Validate(boot.Options{}); err != nil {
		t.Fatalf("Validate failed with WithEventConsumerFailureHandler: %v", err)
	}
}

type appPublishFactoryStub struct {
	publish      bool
	consume      bool
	native       eventadapter.Publisher
	destinations []string
}

func (f appPublishFactoryStub) Capabilities() eventadapter.Capabilities {
	return eventadapter.Capabilities{
		ContractVersion: eventadapter.ContractVersion,
		Consume:         f.consume,
		Publish:         f.publish,
	}
}
func (appPublishFactoryStub) NewReader(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
	return nil, eventadapter.ErrUnsupportedCapability
}
func (f appPublishFactoryStub) NewPublisher(context.Context) (eventadapter.Publisher, error) {
	return f.native, nil
}
func (f appPublishFactoryStub) PublishDestinations() []string {
	return f.destinations
}

type appCountingPublisher struct {
	count atomic.Int32
}

func (p *appCountingPublisher) Publish(context.Context, eventadapter.Message) error {
	p.count.Add(1)
	return nil
}
func (*appCountingPublisher) Close(context.Context) error { return nil }

type appPublisherCaptureTransport struct {
	publisher publish.Publisher
}

func (t *appPublisherCaptureTransport) Init(c core.Container) error {
	resolved, err := c.Resolve(reflect.TypeFor[publish.Publisher]())
	if err == nil {
		t.publisher = resolved.(publish.Publisher)
	}
	return err
}
func (*appPublisherCaptureTransport) Start() error               { return nil }
func (*appPublisherCaptureTransport) Stop(context.Context) error { return nil }

func TestWithEventPublishDestinationsConfiguresAndRoutesAcrossBrokers(t *testing.T) {
	input := []string{"order.created"}
	opt := WithEventPublishDestinations(input...)
	input[0] = "mutated"

	kafkaPub := &appCountingPublisher{}
	rabbitPub := &appCountingPublisher{}

	application := New(
		WithEventAdapter("kafka", appPublishFactoryStub{publish: true, native: kafkaPub},
			WithEventPublishDestinations("old.topic"),
			opt,
		),
		WithEventAdapter("rabbitmq", appPublishFactoryStub{
			publish:      true,
			native:       rabbitPub,
			destinations: []string{"stock.created"},
		}),
	).(*app)

	got := application.eventAdapters[0].Options.PublishDestinations
	if len(got) != 1 || got[0] != "order.created" {
		t.Fatalf("PublishDestinations = %v, want [order.created]", got)
	}
	if err := application.Validate(boot.Options{}); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}

	capture := &appPublisherCaptureTransport{}
	application.RegisterTransport(capture)
	prepared, err := application.Prepare(t.Context(), boot.Options{})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	t.Cleanup(func() {
		if err := prepared.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	if err := capture.publisher.Event(t.Context(), "order.created", publish.Fields{"id": 1}); err != nil {
		t.Fatalf("kafka publish failed: %v", err)
	}
	if err := capture.publisher.Event(t.Context(), "stock.created", publish.Fields{"id": 2}); err != nil {
		t.Fatalf("rabbitmq publish failed: %v", err)
	}
	if err := capture.publisher.Event(t.Context(), "unknown.topic", nil); !errors.Is(err, publish.ErrDestinationUnrouted) {
		t.Fatalf("unmapped destination err = %v, want ErrDestinationUnrouted", err)
	}
	if err := capture.publisher.Event(t.Context(), "order.created", nil, publish.WithAdapters("kafka", "missing")); !errors.Is(err, publish.ErrUnknownAdapter) {
		t.Fatalf("unknown adapter err = %v, want ErrUnknownAdapter", err)
	}
	if kafkaPub.count.Load() != 1 || rabbitPub.count.Load() != 1 {
		t.Fatalf("publish counts mismatch: kafka=%d rabbitmq=%d", kafkaPub.count.Load(), rabbitPub.count.Load())
	}

	consumeOnlyApp := New(WithEventAdapter("consumer", appEventFactoryStub{}, WithEventPublishDestinations("order.created")))
	if err := consumeOnlyApp.Validate(boot.Options{}); err == nil || !strings.Contains(err.Error(), "EVENT_PUBLISH_DESTINATIONS_UNSUPPORTED") {
		t.Fatalf("consume-only adapter Validate err = %v, want EVENT_PUBLISH_DESTINATIONS_UNSUPPORTED", err)
	}
}

type appTestInterceptorDep struct{}

type appTestDIInterceptor struct{ dep *appTestInterceptorDep }

func (*appTestDIInterceptor) Constructor(dep *appTestInterceptorDep) *appTestDIInterceptor {
	return &appTestDIInterceptor{dep: dep}
}
func (*appTestDIInterceptor) PreHandle(contextapi.Ctx, core.HandlerMeta) error { return nil }
func (*appTestDIInterceptor) PostHandle(contextapi.Ctx, core.HandlerMeta)      {}
func (*appTestDIInterceptor) BeforeResponse(contextapi.Ctx, core.HandlerMeta, error) error {
	return nil
}
func (*appTestDIInterceptor) AfterCompletion(contextapi.Ctx, core.HandlerMeta, error) {}

func TestAppValidateInterceptorDIContract(t *testing.T) {
	t.Run("unregistered non-nil and typed-nil rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			marker core.Interceptor
		}{
			{"non-nil", &appTestInterceptor{}},
			{"typed-nil", (*appTestInterceptor)(nil)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				application := New()
				application.InterceptorFor(boot.InterceptorHTTP, tc.marker)
				err := application.Validate(boot.Options{})
				if err == nil || !strings.Contains(err.Error(), "INTERCEPTOR_UNREGISTERED") {
					t.Fatalf("Validate error = %v, want INTERCEPTOR_UNREGISTERED", err)
				}
			})
		}
	})

	t.Run("registered with missing dependency rejected", func(t *testing.T) {
		application := New()
		application.Constructor(constructor.Interceptor(&appTestDIInterceptor{}))
		application.InterceptorFor(boot.InterceptorHTTP, &appTestDIInterceptor{})
		err := application.Validate(boot.Options{})
		if err == nil || !strings.Contains(err.Error(), "COMPONENT_DEPENDENCIES_INVALID") {
			t.Fatalf("Validate error = %v, want dependency error", err)
		}
	})

	t.Run("built-in CORS via constructor.Custom validates cleanly", func(t *testing.T) {
		application := New()
		application.Constructor(constructor.Custom(func() (*cors.CORSInterceptor, error) {
			return cors.NewValidated(cors.Config{AllowOrigins: []string{"https://app.example"}})
		}))
		application.InterceptorFor(boot.InterceptorHTTP, (*cors.CORSInterceptor)(nil))
		if err := application.Validate(boot.Options{}); err != nil {
			t.Fatalf("Validate failed for custom CORS interceptor: %v", err)
		}
	})
}
