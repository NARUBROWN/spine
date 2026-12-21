package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	adapter "github.com/NARUBROWN/spine/contract/http"
	wsadapter "github.com/NARUBROWN/spine/contract/websocket"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/configuration"
	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/endpoint"
	"github.com/NARUBROWN/spine/internal/event/consumer"
	eventPublish "github.com/NARUBROWN/spine/internal/event/publish"
	"github.com/NARUBROWN/spine/internal/execution"
	"github.com/NARUBROWN/spine/internal/invoker"
	"github.com/NARUBROWN/spine/internal/pipeline"
	spineRouter "github.com/NARUBROWN/spine/internal/router"
	"github.com/NARUBROWN/spine/internal/transport"
	"github.com/NARUBROWN/spine/internal/ws"
	publicPublish "github.com/NARUBROWN/spine/pkg/event/publish"
	publicWS "github.com/NARUBROWN/spine/pkg/ws"
)

// Prepare는 실행 작업이나 리스너를 시작하지 않고 앱 자원을 준비합니다.
func Prepare(ctx context.Context, config Config) (*Application, error) {
	if isNilHTTPValue(ctx) {
		return nil, ErrInvalidContext
	}
	config = snapshotConfig(config)
	resources, err := validate(config)
	if err != nil {
		return nil, err
	}
	return prepare(ctx, config, resources)
}

func prepare(ctx context.Context, config Config, resources []configuration.OpenAPIResource) (result *Application, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var openAPIDocument []byte
	openAPIResources := map[string]configuration.OpenAPIResource{}

	logger := resolveLogger(config.Logger)
	application := &Application{config: config, logger: logger, closeDone: make(chan struct{})}
	ready := false
	defer func() {
		if !ready {
			if closeErr := application.closeWithTimeout(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	logger.Info("initializing container", "component", "bootstrap")
	// 컨테이너 생성
	container := container.New()

	logger.Info("registering constructors", "component", "bootstrap", "count", len(config.Constructors))
	// 생성자 등록(HTTP/컨슈머 공통)
	for _, constructor := range config.Constructors {
		logger.Info("registering constructor", "component", "bootstrap", "type", fmt.Sprintf("%T", constructor))
		if err := container.RegisterConstructor(constructor); err != nil {
			return nil, err
		}
	}

	application.wsSender = ws.NewSender()
	if err := container.RegisterConstructor(func() publicWS.Sender { return application.wsSender }); err != nil {
		return nil, err
	}
	var eventPublishers []eventPublish.Binding
	for _, binding := range config.EventAdapters {
		if !binding.Factory.Capabilities().Publish {
			continue
		}
		publisher, err := binding.Factory.NewPublisher(ctx)
		var managed *eventPublish.PlatformPublisher
		if !isNilHTTPValue(publisher) {
			managed = eventPublish.NewPlatformPublisher(binding.Factory, publisher, binding.Options.PublisherErrorHistory)
			managed.SetLogger(logger)
			application.publishers = append(application.publishers, publisherCloser{name: binding.Name, close: managed.Close})
		}
		if err != nil {
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("[Bootstrap] %s publisher initialization failed: %w", binding.Name, err)
		}
		if isNilHTTPValue(publisher) {
			return nil, fmt.Errorf("%w: %s returned a nil publisher", eventadapter.ErrInvalidAdapter, binding.Name)
		}
		eventPublishers = append(eventPublishers, eventPublish.Binding{
			Name:         binding.Name,
			Publisher:    managed,
			Destinations: resolvePublishDestinations(binding),
		})
	}

	publisher, err := eventPublish.NewPublisher(eventPublishers...)
	if err != nil {
		return nil, err
	}
	application.stopPublishing = publisher.StopAccepting
	application.publishers = append([]publisherCloser{{name: "application event", close: publisher.Close}}, application.publishers...)
	if err := container.RegisterConstructor(func() publicPublish.Publisher { return publisher }); err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(config.CustomTransports) > 0 {
		logger.Info("initializing custom transports", "component", "bootstrap", "count", len(config.CustomTransports))
		facade := &containerFacade{container: container}

		for i, transport := range config.CustomTransports {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if isNilHTTPValue(transport) {
				return nil, fmt.Errorf("[Bootstrap] custom transport[%d] is nil", i)
			}
			if err := transport.Init(facade); err != nil {
				return nil, fmt.Errorf("[Bootstrap] custom transport initialization failed: %w", err)
			}
			application.transports = append(application.transports, transport)
		}

	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := collectControllers(ctx, &config, container); err != nil {
		return nil, err
	}

	if err := configuration.ValidationError(webSocketInterceptorIssues(config)...); err != nil {
		return nil, err
	}

	if config.WebSocketRegistry != nil && len(config.WebSocketRegistry.Registrations()) > 0 {
		if config.HTTP == nil {
			return nil, fmt.Errorf("WebSocket routes require HTTP")
		}
		if err := adapter.ValidateFactory(config.HTTPAdapterFactory, adapter.Requirements{NetHTTPUpgrade: true}); err != nil {
			return nil, err
		}
		if err := wsadapter.ValidateFactory(config.WebSocketAdapterFactory); err != nil {
			return nil, err
		}
		for _, reg := range config.WebSocketRegistry.Registrations() {
			if err := configuration.ValidationError(messageHandlerIssues(reg.Meta, webSocketArgumentResolvers(config.Validator), "WebSocket "+reg.Path, "WEBSOCKET")...); err != nil {
				return nil, err
			}
		}
	}
	if config.HTTP != nil {
		if err := validateCollectedRoutes(config, resources); err != nil {
			return nil, err
		}
	}
	application.config = config
	if config.HTTP != nil && config.HTTP.OpenAPI.Enabled {
		description, describeErr := application.DescribeHTTP()
		if describeErr != nil {
			return nil, describeErr
		}
		openAPIDocument, err = endpoint.OpenAPI(description, config.HTTP.OpenAPI)
		if err != nil {
			return nil, err
		}
		for _, resource := range resources {
			openAPIResources[resource.Path] = resource
		}
	}
	if config.HTTP != nil {
		prefix := config.HTTP.GlobalPrefix
		if prefix != "" {
			if !strings.HasPrefix(prefix, "/") {
				return nil, fmt.Errorf("HTTP global prefix must start with '/'")
			}
			if strings.Contains(prefix, ":") {
				return nil, fmt.Errorf("path parameters are not allowed in the HTTP global prefix")
			}
			if strings.Contains(prefix, "*") {
				return nil, fmt.Errorf("wildcards are not allowed in the HTTP global prefix")
			}
			prefix = strings.TrimSuffix(prefix, "/")
			logger.Info("applied HTTP global prefix", "component", "bootstrap", "prefix", prefix)
		}

		logger.Info("configuring HTTP routes", "component", "bootstrap", "count", len(config.Routes))
		// 라우터 생성 및 라우트 등록
		router := spineRouter.NewRouter()

		registeredPathsByMethod := make(map[string][]string)

		loggedRouteInterceptors := make(map[reflect.Type]bool)

		for _, route := range config.Routes {
			meta, err := spineRouter.Meta(route)
			if err != nil {
				return nil, err
			}

			resolved := make([]core.Interceptor, len(route.Interceptors))
			for i, interceptor := range route.Interceptors {
				interceptorType := reflect.TypeOf(interceptor)
				if interceptorType == nil {
					return nil, fmt.Errorf("[Bootstrap] route interceptor[%d] is nil", i)
				}
				value := reflect.ValueOf(interceptor)

				// 같은 타입의 인터셉터 로깅은 한 번만 남긴다.
				logged := loggedRouteInterceptors[interceptorType]

				if interceptorType.Kind() == reflect.Pointer && value.IsNil() {
					if !logged {
						logger.Info("created route interceptor from container", "component", "bootstrap", "interceptor", interceptorType.Elem().Name())
						loggedRouteInterceptors[interceptorType] = true
					}

					inst, err := container.Resolve(interceptorType)
					if err != nil {
						return nil, fmt.Errorf("[Bootstrap] failed to create route interceptor: %w", err)
					}
					resolved[i] = inst.(core.Interceptor)
				} else {
					if !logged {
						logger.Info("using route interceptor instance", "component", "bootstrap", "interceptor", fmt.Sprintf("%T", interceptor))
						loggedRouteInterceptors[interceptorType] = true
					}
					resolved[i] = interceptor
				}
			}

			meta.Interceptors = resolved
			fullPath, err := joinPath(prefix, route.Path)
			if err != nil {
				return nil, err
			}
			logger.Info("registered HTTP route", "component", "bootstrap", "method", route.Method, "path", fullPath)

			if err := assertNoAmbiguousRoute(route.Method, fullPath, registeredPathsByMethod[route.Method]); err != nil {
				return nil, err
			}
			registeredPathsByMethod[route.Method] = append(registeredPathsByMethod[route.Method], fullPath)

			router.Register(route.Method, fullPath, meta)
		}

		logger.Info("warming up controller dependencies", "component", "bootstrap")
		// 미리 초기화할 컴포넌트
		if err := container.WarmUp(router.ControllerTypes()); err != nil {
			return nil, fmt.Errorf("[Bootstrap] HTTP controller warm-up failed: %w", err)
		}

		logger.Info("building execution pipeline", "component", "bootstrap")
		httpInvoker := invoker.NewInvoker(container)
		httpPipeline := pipeline.NewPipeline(router, httpInvoker)
		httpPipeline.SetLogger(logger)

		logger.Info("registering argument resolvers", "component", "bootstrap")
		httpPipeline.AddArgumentResolver(endpoint.Resolvers(config.Validator)...)
		httpPipeline.AddReturnValueHandler(endpoint.Returns()...)

		logger.Info("registering interceptors", "component", "bootstrap")

		resolvedHTTPInterceptors, err := resolveGlobalInterceptors(container, config)
		if err != nil {
			return nil, err
		}
		for _, interceptor := range resolvedHTTPInterceptors {
			httpPipeline.AddInterceptor(interceptor)
		}

		if err := ctx.Err(); err != nil {
			return nil, err
		}
		logger.Info("mounting HTTP adapter", "component", "bootstrap")

		// WebSocket 런타임은 업그레이드 이후의 연결과 메시지를 계속 소유합니다.
		var upgrades []adapter.NetHTTPUpgradeRoute
		if config.WebSocketRegistry != nil && len(config.WebSocketRegistry.Registrations()) > 0 {
			wsRegistrations := config.WebSocketRegistry.Registrations()
			controllerTypes := make([]reflect.Type, 0, len(wsRegistrations))
			for _, registration := range wsRegistrations {
				if registration.Meta.ControllerType != nil {
					controllerTypes = append(controllerTypes, registration.Meta.ControllerType)
				}
			}
			if err := container.WarmUp(controllerTypes); err != nil {
				return nil, fmt.Errorf("[Bootstrap] WebSocket controller warm-up failed: %w", err)
			}
			logger.Info("configuring WebSocket runtime", "component", "bootstrap")
			logger.Info("configuring WebSocket routes", "component", "bootstrap", "count", len(wsRegistrations))

			wsAdapter, err := config.WebSocketAdapterFactory.New(ws.AdapterOptions(config.HTTP.WebSocket))
			if err != nil {
				return nil, fmt.Errorf("[Bootstrap] failed to configure WebSocket adapter: %w", err)
			}
			if err := wsadapter.ValidateAdapter(wsAdapter); err != nil {
				return nil, err
			}
			resolvedWSInterceptors, err := resolveInterceptors(container, config.WebSocketInterceptors, true)
			if err != nil {
				return nil, fmt.Errorf("WebSocket: %w", err)
			}
			if err := rejectLegacyHandshakeHook(resolvedWSInterceptors); err != nil {
				return nil, err
			}
			upgradeInterceptors, err := resolveInterceptors(container, config.WebSocketUpgradeInterceptors, true)
			if err != nil {
				return nil, fmt.Errorf("WebSocket upgrade: %w", err)
			}
			application.wsRuntime = ws.NewRuntime(
				invoker.NewInvoker(container),
				wsAdapter,
				config.HTTP.WebSocket,
				resolvedWSInterceptors,
				upgradeInterceptors...,
			)

			application.wsRuntime.UseSender(application.wsSender)
			application.wsRuntime.UseValidator(config.Validator)
			application.wsRuntime.UseLogger(logger)

			for _, reg := range wsRegistrations {
				resolved, err := resolveInterceptors(container, reg.Interceptors, false)
				if err != nil {
					return nil, fmt.Errorf("WebSocket %s: %w", reg.Path, err)
				}
				if err := rejectLegacyHandshakeHook(resolved); err != nil {
					return nil, fmt.Errorf("WebSocket %s: %w", reg.Path, err)
				}
				upgradesForRoute, err := resolveInterceptors(container, reg.UpgradeInterceptors, false)
				if err != nil {
					return nil, fmt.Errorf("WebSocket %s upgrade: %w", reg.Path, err)
				}
				reg.Interceptors = resolved
				reg.UpgradeInterceptors = upgradesForRoute
				logger.Info("registered WebSocket route", "component", "bootstrap", "path", reg.Path)
				upgrades = append(upgrades, adapter.NetHTTPUpgradeRoute{
					Path: reg.Path,
					Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						application.wsRuntime.HandleConn(w, r, reg)
					}),
				})
			}
		}

		httpConfig := adapter.Config{
			Options: serverOptions(*config.HTTP),
			Serve:   adapter.ServeOptions{TLS: config.HTTP.TLS},
			Execute: func(scope adapter.HTTPContext) (executionErr error) {
				request := transport.NewHTTPContext(scope, config.HTTP.MultipartMemoryBytes)
				defer func() { executionErr = errors.Join(executionErr, request.Cleanup()) }()
				if resource, ok := openAPIResources[request.Path()]; ok && (scope.Method() == http.MethodGet || scope.Method() == http.MethodHead) {
					scope.Writer().SetHeader("Content-Type", resource.ContentType)
					scope.Writer().SetHeader("Cache-Control", "no-cache")
					scope.Writer().SetHeader("X-Content-Type-Options", "nosniff")
					if scope.Method() == http.MethodHead {
						return scope.Writer().WriteStatus(http.StatusOK)
					}
					return scope.Writer().WriteString(http.StatusOK, resource.Body)
				}
				if len(openAPIDocument) > 0 && request.Path() == configuration.DocumentPath(config.HTTP.OpenAPI) && (scope.Method() == http.MethodGet || scope.Method() == http.MethodHead) {
					scope.Writer().SetHeader("Cache-Control", "no-cache")
					if scope.Method() == http.MethodHead {
						scope.Writer().SetHeader("Content-Type", "application/json")
						return scope.Writer().WriteStatus(http.StatusOK)
					}
					return scope.Writer().WriteJSON(http.StatusOK, append([]byte(nil), openAPIDocument...))
				}
				return httpPipeline.Execute(execution.NewHTTPContext(request))
			},
		}
		var server adapter.HTTPAdapter
		if len(upgrades) > 0 {
			server, err = config.HTTPAdapterFactory.(adapter.NetHTTPUpgradeFactory).NewWithNetHTTPUpgrades(httpConfig, upgrades)
		} else {
			server, err = config.HTTPAdapterFactory.New(httpConfig)
		}
		if !isNilHTTPValue(server) {
			application.server = server
		}
		if err != nil {
			return nil, fmt.Errorf("[Bootstrap] failed to configure HTTP adapter: %w", err)
		}
		if err := adapter.ValidateAdapter(server, config.HTTPAdapterFactory.Capabilities()); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 컨슈머 컨트롤러 미리 초기화
	if config.ConsumerRegistry != nil {
		logger.Info("warming up consumer controller dependencies", "component", "bootstrap")
		consumerRegistrations := config.ConsumerRegistry.Registrations()
		logger.Info("configuring consumer routes", "component", "bootstrap", "count", len(consumerRegistrations))
		var consumerTypes []reflect.Type
		for _, reg := range consumerRegistrations {
			logger.Info("registered consumer route", "component", "bootstrap", "topic", reg.Topic)
			consumerTypes = append(consumerTypes, reg.Meta.ControllerType)
		}
		if err := container.WarmUp(consumerTypes); err != nil {
			return nil, fmt.Errorf("[Bootstrap] consumer controller warm-up failed: %w", err)
		}
	}

	if config.ConsumerRegistry != nil && len(config.ConsumerRegistry.Registrations()) > 0 {
		for _, binding := range config.EventAdapters {
			if !binding.Factory.Capabilities().Consume {
				continue
			}
			runtime := consumer.NewRuntime(config.ConsumerRegistry,
				consumer.NewPlatformFactory(binding.Factory, binding.Options),
				invoker.NewInvoker(container), config.Validator, binding.Options.ConsumerErrorHistory)
			runtime.SetLogger(logger)
			application.consumers = append(application.consumers, consumerRuntime{name: binding.Name, runtime: runtime})
			if err := runtime.PrepareWithRetry(ctx); err != nil {
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return nil, ctx.Err()
				}
				return nil, fmt.Errorf("[Bootstrap] %s consumer validation failed: %w", binding.Name, err)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hooks, err := bindShutdownHooks(config.ShutdownHooks, container)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	application.shutdownHooks = hooks
	ready = true
	return application, nil
}

func resolvePublishDestinations(binding EventAdapterBinding) []string {
	if len(binding.Options.PublishDestinations) > 0 {
		return slices.Clone(binding.Options.PublishDestinations)
	}
	if source, ok := binding.Factory.(eventadapter.DestinationSource); ok {
		if destinations := source.PublishDestinations(); len(destinations) > 0 {
			return slices.Clone(destinations)
		}
	}
	return nil
}
