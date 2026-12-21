package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	adapter "github.com/NARUBROWN/spine/contract/http"
	wsadapter "github.com/NARUBROWN/spine/contract/websocket"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/interceptor/cors"
	"github.com/NARUBROWN/spine/internal/container"
	spineRouter "github.com/NARUBROWN/spine/internal/router"
	"github.com/NARUBROWN/spine/pkg/api"
	"github.com/NARUBROWN/spine/pkg/boot"
	"github.com/NARUBROWN/spine/pkg/httpx"
	contextapi "github.com/NARUBROWN/spine/pkg/spine"
	pkgws "github.com/NARUBROWN/spine/pkg/ws"
)

type diInterceptorDep struct {
	label string
}

type diHTTPInterceptor struct {
	dep   *diInterceptorDep
	field string
	calls *atomic.Int32
}

func (i *diHTTPInterceptor) PreHandle(ctx contextapi.Ctx, _ core.HandlerMeta) error {
	if i.calls != nil {
		i.calls.Add(1)
	}
	label := ""
	if i.dep != nil {
		label = i.dep.label
	}
	ctx.ExecutionContext().Set("di-label", label)
	ctx.ExecutionContext().Set("di-field", i.field)
	return nil
}
func (*diHTTPInterceptor) PostHandle(contextapi.Ctx, core.HandlerMeta) {}
func (*diHTTPInterceptor) BeforeResponse(contextapi.Ctx, core.HandlerMeta, error) error {
	return nil
}
func (*diHTTPInterceptor) AfterCompletion(contextapi.Ctx, core.HandlerMeta, error) {}

type diWSInterceptor struct {
	dep   *diInterceptorDep
	field string
}

func (*diWSInterceptor) PreMessage(contextapi.WebSocketCtx, core.HandlerMeta) error { return nil }
func (*diWSInterceptor) PostMessage(contextapi.WebSocketCtx, core.HandlerMeta)      {}
func (*diWSInterceptor) BeforeMessageCompletion(contextapi.WebSocketCtx, core.HandlerMeta, error) error {
	return nil
}
func (*diWSInterceptor) AfterMessageCompletion(contextapi.WebSocketCtx, core.HandlerMeta, error) {}

type diWSUpgradeInterceptor struct {
	dep   *diInterceptorDep
	field string
}

func (*diWSUpgradeInterceptor) BeforeUpgrade(context.Context, pkgws.Handshake, core.HandlerMeta) error {
	return nil
}

type diRouteController struct {
	register func(*api.Registry)
}

func (c *diRouteController) RegisterRoutes(r *api.Registry) {
	if c.register != nil {
		c.register(r)
	}
}

func assertConfigIssueCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", wantCode)
	}
	configErr, ok := err.(*boot.ConfigError)
	if !ok {
		t.Fatalf("error = %T (%v), want *boot.ConfigError with %s", err, err, wantCode)
	}
	for _, issue := range configErr.Issues {
		if issue.Code == wantCode {
			return
		}
	}
	t.Fatalf("ConfigError issues = %+v, want code %s", configErr.Issues, wantCode)
}

func TestValidateAndPrepareRejectUnregisteredInterceptors(t *testing.T) {
	wsFactory := &testWSFactory{version: wsadapter.ContractVersion, instance: &testWSAdapter{}}
	httpFactory := &upgradeConfigurableFactory{
		configurableFactory: configurableFactory{
			capabilities: adapter.Capabilities{ContractVersion: adapter.ContractVersion, NetHTTPHandler: true, NetHTTPUpgrade: true},
			newAdapter:   testHTTPFactory{}.New,
		},
	}

	cases := []struct {
		name   string
		config Config
	}{
		{
			name: "global HTTP non-nil marker",
			config: Config{
				HTTP:               &boot.HTTPOptions{},
				HTTPAdapterFactory: testHTTPFactory{},
				Interceptors:       []core.Interceptor{&diHTTPInterceptor{field: "raw"}},
			},
		},
		{
			name: "global HTTP typed-nil marker",
			config: Config{
				HTTP:               &boot.HTTPOptions{},
				HTTPAdapterFactory: testHTTPFactory{},
				Interceptors:       []core.Interceptor{(*diHTTPInterceptor)(nil)},
			},
		},
		{
			name: "scoped HTTP non-nil marker",
			config: Config{
				HTTP:               &boot.HTTPOptions{},
				HTTPAdapterFactory: testHTTPFactory{},
				ScopedInterceptors: []InterceptorBinding{{Interceptor: &diHTTPInterceptor{field: "raw"}, Scope: boot.InterceptorHTTP}},
			},
		},
		{
			name: "scoped HTTP typed-nil marker",
			config: Config{
				HTTP:               &boot.HTTPOptions{},
				HTTPAdapterFactory: testHTTPFactory{},
				ScopedInterceptors: []InterceptorBinding{{Interceptor: (*diHTTPInterceptor)(nil), Scope: boot.InterceptorHTTP}},
			},
		},
		{
			name: "legacy route HTTP non-nil marker",
			config: Config{
				HTTP:               &boot.HTTPOptions{},
				HTTPAdapterFactory: testHTTPFactory{},
				Constructors:       []any{func() *testController { return &testController{} }},
				Routes: []spineRouter.RouteSpec{{
					Method:       http.MethodGet,
					Path:         "/items",
					Handler:      (*testController).Handle,
					Interceptors: []core.Interceptor{&diHTTPInterceptor{field: "raw"}},
				}},
			},
		},
		{
			name: "legacy route HTTP typed-nil marker",
			config: Config{
				HTTP:               &boot.HTTPOptions{},
				HTTPAdapterFactory: testHTTPFactory{},
				Constructors:       []any{func() *testController { return &testController{} }},
				Routes: []spineRouter.RouteSpec{{
					Method:       http.MethodGet,
					Path:         "/items",
					Handler:      (*testController).Handle,
					Interceptors: []core.Interceptor{(*diHTTPInterceptor)(nil)},
				}},
			},
		},
		{
			name: "global WS non-nil marker",
			config: Config{
				HTTP:                    &boot.HTTPOptions{},
				HTTPAdapterFactory:      httpFactory,
				WebSocketAdapterFactory: wsFactory,
				WebSocketInterceptors:   []core.WebSocketInterceptor{&diWSInterceptor{field: "raw"}},
			},
		},
		{
			name: "global WS typed-nil marker",
			config: Config{
				HTTP:                    &boot.HTTPOptions{},
				HTTPAdapterFactory:      httpFactory,
				WebSocketAdapterFactory: wsFactory,
				WebSocketInterceptors:   []core.WebSocketInterceptor{(*diWSInterceptor)(nil)},
			},
		},
		{
			name: "global WS upgrade non-nil marker",
			config: Config{
				HTTP:                         &boot.HTTPOptions{},
				HTTPAdapterFactory:           httpFactory,
				WebSocketAdapterFactory:      wsFactory,
				WebSocketUpgradeInterceptors: []core.WebSocketUpgradeInterceptor{&diWSUpgradeInterceptor{field: "raw"}},
			},
		},
		{
			name: "global WS upgrade typed-nil marker",
			config: Config{
				HTTP:                         &boot.HTTPOptions{},
				HTTPAdapterFactory:           httpFactory,
				WebSocketAdapterFactory:      wsFactory,
				WebSocketUpgradeInterceptors: []core.WebSocketUpgradeInterceptor{(*diWSUpgradeInterceptor)(nil)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertConfigIssueCode(t, Validate(tc.config), "INTERCEPTOR_UNREGISTERED")
			prepared, err := Prepare(context.Background(), tc.config)
			if prepared != nil {
				_ = prepared.Close(context.Background())
			}
			assertConfigIssueCode(t, err, "INTERCEPTOR_UNREGISTERED")
		})
	}
}

func TestPrepareRejectsUnregisteredCollectedRouteInterceptors(t *testing.T) {
	wsFactory := &testWSFactory{version: wsadapter.ContractVersion, instance: &testWSAdapter{}}
	httpFactory := &upgradeConfigurableFactory{
		configurableFactory: configurableFactory{
			capabilities: adapter.Capabilities{ContractVersion: adapter.ContractVersion, NetHTTPHandler: true, NetHTTPUpgrade: true},
			newAdapter:   testHTTPFactory{}.New,
		},
	}

	cases := []struct {
		name     string
		register func(*api.Registry)
	}{
		{
			name: "RegisterRoutes HTTP non-nil marker",
			register: func(r *api.Registry) {
				r.GET("/items", func() httpx.Response[string] { return httpx.Response[string]{Body: "ok"} }, api.Interceptors(&diHTTPInterceptor{field: "raw"}))
			},
		},
		{
			name: "RegisterRoutes HTTP typed-nil marker",
			register: func(r *api.Registry) {
				r.GET("/items", func() httpx.Response[string] { return httpx.Response[string]{Body: "ok"} }, api.Interceptors((*diHTTPInterceptor)(nil)))
			},
		},
		{
			name: "RegisterRoutes group HTTP marker",
			register: func(r *api.Registry) {
				r.Group("/v1", api.Interceptors(&diHTTPInterceptor{field: "raw"})).GET("/items", func() httpx.Response[string] {
					return httpx.Response[string]{Body: "ok"}
				})
			},
		},
		{
			name: "RegisterRoutes WS non-nil marker",
			register: func(r *api.Registry) {
				r.WS("/ws", func(context.Context) error { return nil }, api.WebSocketInterceptors(&diWSInterceptor{field: "raw"}))
			},
		},
		{
			name: "RegisterRoutes WS typed-nil marker",
			register: func(r *api.Registry) {
				r.WS("/ws", func(context.Context) error { return nil }, api.WebSocketInterceptors((*diWSInterceptor)(nil)))
			},
		},
		{
			name: "RegisterRoutes WS upgrade non-nil marker",
			register: func(r *api.Registry) {
				r.WS("/ws", func(context.Context) error { return nil }, api.WebSocketUpgradeInterceptors(&diWSUpgradeInterceptor{field: "raw"}))
			},
		},
		{
			name: "RegisterRoutes WS upgrade typed-nil marker",
			register: func(r *api.Registry) {
				r.WS("/ws", func(context.Context) error { return nil }, api.WebSocketUpgradeInterceptors((*diWSUpgradeInterceptor)(nil)))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := Prepare(context.Background(), Config{
				HTTP:                    &boot.HTTPOptions{},
				HTTPAdapterFactory:      httpFactory,
				WebSocketAdapterFactory: wsFactory,
				Constructors: []any{
					func() *diRouteController { return &diRouteController{register: tc.register} },
				},
			})
			if prepared != nil {
				_ = prepared.Close(context.Background())
			}
			assertConfigIssueCode(t, err, "INTERCEPTOR_UNREGISTERED")
		})
	}
}

func TestValidateRejectsInterceptorWithMissingDependencyWithoutInvokingConstructors(t *testing.T) {
	invoked := false
	cfg := Config{
		HTTP:               &boot.HTTPOptions{},
		HTTPAdapterFactory: testHTTPFactory{},
		Constructors: []any{
			func(dep *diInterceptorDep) *diHTTPInterceptor {
				invoked = true
				return &diHTTPInterceptor{dep: dep}
			},
		},
		ScopedInterceptors: []InterceptorBinding{
			{Interceptor: &diHTTPInterceptor{}, Scope: boot.InterceptorHTTP},
		},
	}

	assertConfigIssueCode(t, Validate(cfg), "INTERCEPTOR_DEPENDENCIES_INVALID")
	if invoked {
		t.Fatal("Validate must not invoke interceptor constructors")
	}

	prepared, err := Prepare(context.Background(), cfg)
	if prepared != nil {
		_ = prepared.Close(context.Background())
	}
	assertConfigIssueCode(t, err, "INTERCEPTOR_DEPENDENCIES_INVALID")
	if invoked {
		t.Fatal("Prepare must reject missing interceptor dependency before invoking constructor")
	}
}

func TestResolveInterceptorsIgnoresMarkerFieldsAndDeduplicatesGlobal(t *testing.T) {
	ctr := container.New()
	var calls atomic.Int32
	if err := ctr.RegisterConstructor(func() *diInterceptorDep { return &diInterceptorDep{label: "from-container"} }); err != nil {
		t.Fatal(err)
	}
	if err := ctr.RegisterConstructor(func(dep *diInterceptorDep) *diHTTPInterceptor {
		return &diHTTPInterceptor{dep: dep, field: "singleton", calls: &calls}
	}); err != nil {
		t.Fatal(err)
	}

	resolved, err := resolveGlobalInterceptors(ctr, Config{
		Interceptors: []core.Interceptor{
			&diHTTPInterceptor{field: "ignored-raw"},
			(*diHTTPInterceptor)(nil),
		},
		ScopedInterceptors: []InterceptorBinding{
			{Interceptor: &diHTTPInterceptor{field: "ignored-scoped"}, Scope: boot.InterceptorHTTP},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 {
		t.Fatalf("len(resolved) = %d, want 1", len(resolved))
	}
	got, ok := resolved[0].(*diHTTPInterceptor)
	if !ok {
		t.Fatalf("resolved[0] = %T, want *diHTTPInterceptor", resolved[0])
	}
	if got.dep == nil || got.dep.label != "from-container" || got.field != "singleton" {
		t.Fatalf("resolved interceptor did not come from container singleton: %+v", got)
	}
}

func TestPrepareResolvesContainerSingletonAndBuiltInCORS(t *testing.T) {
	var interceptorCalls atomic.Int32
	var corsConstructs atomic.Int32
	var seenLabel, seenField string

	httpFactory := &configurableFactory{
		capabilities: adapter.Capabilities{ContractVersion: adapter.ContractVersion, NetHTTPHandler: true},
		newAdapter: func(cfg adapter.Config) (adapter.HTTPAdapter, error) {
			return &testHTTPAdapter{server: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = cfg.Execute(&minimalTestHTTPContext{req: r, w: w})
			})}}, nil
		},
	}

	cfg := Config{
		HTTP:               &boot.HTTPOptions{},
		HTTPAdapterFactory: httpFactory,
		Constructors: []any{
			func() *diInterceptorDep { return &diInterceptorDep{label: "injected-dep"} },
			func(dep *diInterceptorDep) *diHTTPInterceptor {
				return &diHTTPInterceptor{dep: dep, field: "from-di", calls: &interceptorCalls}
			},
			func() (*cors.CORSInterceptor, error) {
				corsConstructs.Add(1)
				return cors.NewValidated(cors.Config{
					AllowOrigins: []string{"https://app.example"},
					AllowMethods: []string{"GET"},
				})
			},
			func() *diRouteController {
				return &diRouteController{register: func(r *api.Registry) {
					r.GET("/check", func(ctx contextapi.Ctx) httpx.Response[string] {
						if v, ok := ctx.ExecutionContext().Get("di-label"); ok {
							seenLabel = v.(string)
						}
						if v, ok := ctx.ExecutionContext().Get("di-field"); ok {
							seenField = v.(string)
						}
						return httpx.Response[string]{Body: "ok"}
					}, api.Interceptors(&diHTTPInterceptor{field: "ignored-route-field"}))
				}}
			},
		},
		ScopedInterceptors: []InterceptorBinding{
			{Interceptor: &diHTTPInterceptor{field: "ignored-global-field"}, Scope: boot.InterceptorHTTP},
			{Interceptor: (*diHTTPInterceptor)(nil), Scope: boot.InterceptorHTTP},
			{Interceptor: (*cors.CORSInterceptor)(nil), Scope: boot.InterceptorHTTP},
		},
	}

	if err := Validate(cfg); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if corsConstructs.Load() != 0 {
		t.Fatalf("Validate invoked CORS constructor %d times, want 0", corsConstructs.Load())
	}

	prepared, err := Prepare(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	defer prepared.Close(context.Background())

	if corsConstructs.Load() != 1 {
		t.Fatalf("CORS constructor calls = %d, want 1", corsConstructs.Load())
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/check", nil)
	req.Header.Set("Origin", "https://app.example")
	prepared.HTTPAdapter().(adapter.NetHTTPHandlerProvider).Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if seenLabel != "injected-dep" || seenField != "from-di" {
		t.Fatalf("handler observed label=%q field=%q, want injected-dep / from-di", seenLabel, seenField)
	}
	// Deduplicated global (1) + route (1) = 2 executions of the same container singleton.
	if interceptorCalls.Load() != 2 {
		t.Fatalf("interceptor calls = %d, want 2 (1 deduplicated global + 1 route)", interceptorCalls.Load())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want https://app.example", got)
	}
}

func TestPrepareFailsWhenCustomInterceptorConstructorReturnsError(t *testing.T) {
	wantErr := errors.New("bad cors policy")
	cfg := Config{
		HTTP:               &boot.HTTPOptions{},
		HTTPAdapterFactory: testHTTPFactory{},
		Constructors: []any{
			func() (*cors.CORSInterceptor, error) { return nil, wantErr },
		},
		ScopedInterceptors: []InterceptorBinding{
			{Interceptor: (*cors.CORSInterceptor)(nil), Scope: boot.InterceptorHTTP},
		},
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	prepared, err := Prepare(context.Background(), cfg)
	if prepared != nil {
		_ = prepared.Close(context.Background())
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("Prepare error = %v, want %v", err, wantErr)
	}
}

// minimalTestHTTPContext adapts httptest.ResponseRecorder for kernel pipeline execution tests.
type minimalTestHTTPContext struct {
	req       *http.Request
	w         http.ResponseWriter
	committed bool
}

func (c *minimalTestHTTPContext) Context() context.Context { return c.req.Context() }
func (c *minimalTestHTTPContext) Method() string           { return c.req.Method }
func (c *minimalTestHTTPContext) RawPath() string          { return c.req.URL.EscapedPath() }
func (c *minimalTestHTTPContext) RawQuery() string         { return c.req.URL.RawQuery }
func (c *minimalTestHTTPContext) Header(name string) string {
	return c.req.Header.Get(name)
}
func (c *minimalTestHTTPContext) Headers() map[string][]string { return c.req.Header.Clone() }
func (c *minimalTestHTTPContext) Body() io.Reader              { return c.req.Body }
func (c *minimalTestHTTPContext) Writer() adapter.ResponseWriter {
	return &minimalTestResponseWriter{w: c.w, committed: &c.committed}
}

type minimalTestResponseWriter struct {
	w         http.ResponseWriter
	committed *bool
}

func (w *minimalTestResponseWriter) SetHeader(k, v string) { w.w.Header().Set(k, v) }
func (w *minimalTestResponseWriter) AddHeader(k, v string) { w.w.Header().Add(k, v) }
func (w *minimalTestResponseWriter) IsCommitted() bool     { return *w.committed }
func (w *minimalTestResponseWriter) WriteStatus(status int) error {
	*w.committed = true
	w.w.WriteHeader(status)
	return nil
}
func (w *minimalTestResponseWriter) WriteString(status int, body string) error {
	*w.committed = true
	w.w.WriteHeader(status)
	_, err := w.w.Write([]byte(body))
	return err
}
func (w *minimalTestResponseWriter) WriteJSON(status int, body json.RawMessage) error {
	*w.committed = true
	w.w.Header().Set("Content-Type", "application/json")
	w.w.WriteHeader(status)
	_, err := w.w.Write(body)
	return err
}
func (w *minimalTestResponseWriter) WriteBytes(status int, body []byte) error {
	*w.committed = true
	w.w.WriteHeader(status)
	_, err := w.w.Write(body)
	return err
}
