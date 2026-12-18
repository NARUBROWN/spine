package ws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	validation "github.com/NARUBROWN/spine/contract/validator"
	wsadapter "github.com/NARUBROWN/spine/contract/websocket"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/configuration"
	"github.com/NARUBROWN/spine/internal/execution"
	"github.com/NARUBROWN/spine/internal/httpfailure"
	"github.com/NARUBROWN/spine/internal/invoker"
	wsresolver "github.com/NARUBROWN/spine/internal/ws/resolver"
	publicws "github.com/NARUBROWN/spine/pkg/ws"
)

const (
	defaultWSHandshakeTimeout = 10 * time.Second
	defaultWSReadTimeout      = 60 * time.Second
	defaultWSWriteTimeout     = 10 * time.Second
	defaultWSMaxMessageBytes  = 1 << 20
	defaultWSCapacityRetry    = 5 * time.Second
)

type normalizedWebSocketOptions struct {
	AllowedOrigins   []string
	TrustedProxies   []*net.IPNet
	MaxConnections   int
	CapacityRetry    time.Duration
	MaxMessageBytes  int64
	HandshakeTimeout time.Duration
	ReadTimeout      time.Duration
	WriteTimeout     time.Duration
	PingInterval     time.Duration
}

type Runtime struct {
	invoker           *invoker.Invoker
	interceptors      []core.WebSocketInterceptor
	argumentResolvers []wsresolver.ArgumentResolver
	sender            *Sender
	adapter           wsadapter.Adapter
	options           normalizedWebSocketOptions
	stopOnce          sync.Once
	stopDone          chan struct{}
	stopPanic         any
	stopErr           error
	ctx               context.Context
	cancel            context.CancelFunc
	// lifecycleMu는 HandleConn 등록과 Stop의 대기 시작을 직렬화합니다.
	// Stop이 시작된 뒤에는 WaitGroup에 새로운 작업이 추가되지 않습니다.
	lifecycleMu sync.Mutex
	stopping    bool
	started     bool
	handlers    sync.WaitGroup
	connMu      sync.Mutex
	conns       map[string]*trackedConn
	// connectionSlots는 활성 연결과 진행 중인 핸드셰이크를 모두 포함합니다.
	// 동시에 여러 핸드셰이크가 진행되어도 최대 연결 수를 넘지 않도록
	// 연결을 업그레이드하기 전에 슬롯을 미리 확보합니다.
	connectionSlots     int
	upgradeInterceptors []core.WebSocketUpgradeInterceptor
	logger              atomic.Pointer[slog.Logger]
}

type trackedConn struct {
	conn     wsadapter.Connection
	gateOnce sync.Once
	gate     chan struct{}
}

func writeDeadline(timeout time.Duration) time.Time {
	if timeout > 0 {
		return time.Now().Add(timeout)
	}
	return time.Time{}
}

func (c *trackedConn) writeMessage(messageType int, data []byte, timeout time.Duration) error {
	return c.writeMessageContext(context.Background(), messageType, data, timeout)
}

func (c *trackedConn) ping(timeout time.Duration) error {
	if err := c.lock(context.Background()); err != nil {
		return err
	}
	defer c.unlock()
	return c.conn.Ping(writeDeadline(timeout))
}

func (c *trackedConn) writeClose(code int, reason string, timeout time.Duration) error {
	return c.writeCloseContext(context.Background(), code, reason, timeout)
}

func (c *trackedConn) writeCloseContext(ctx context.Context, code int, reason string, timeout time.Duration) error {
	if err := c.lock(ctx); err != nil {
		return err
	}
	defer c.unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := writeDeadline(timeout)
	if end, ok := ctx.Deadline(); ok && (deadline.IsZero() || end.Before(deadline)) {
		deadline = end
	}
	return c.conn.WriteClose(code, reason, deadline)
}

func NewRuntime(handlerInvoker *invoker.Invoker, adapter wsadapter.Adapter, opts configuration.WebSocketOptions, interceptors []core.WebSocketInterceptor, upgradeInterceptors ...core.WebSocketUpgradeInterceptor) *Runtime {
	if wsadapter.ValidateAdapter(adapter) != nil {
		panic("ws: adapter cannot be nil")
	}
	if handlerInvoker == nil {
		panic("ws: invoker cannot be nil")
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &Runtime{
		invoker:             handlerInvoker,
		interceptors:        append([]core.WebSocketInterceptor(nil), interceptors...),
		argumentResolvers:   wsresolver.Resolvers(nil),
		adapter:             adapter,
		options:             normalizeWebSocketOptions(opts),
		ctx:                 ctx,
		cancel:              cancel,
		conns:               make(map[string]*trackedConn),
		sender:              NewSender(),
		upgradeInterceptors: append([]core.WebSocketUpgradeInterceptor(nil), upgradeInterceptors...),
	}
}

// AdapterOptions는 커널 기본값을 적용한 연결 설정만 플랫폼에 전달합니다.
func AdapterOptions(opts configuration.WebSocketOptions) wsadapter.Options {
	normalized := normalizeWebSocketOptions(opts)
	return wsadapter.Options{HandshakeTimeout: normalized.HandshakeTimeout, ReadTimeout: normalized.ReadTimeout, MaxMessageBytes: normalized.MaxMessageBytes}
}

func normalizeWebSocketOptions(opts configuration.WebSocketOptions) normalizedWebSocketOptions {
	normalized := normalizedWebSocketOptions{
		AllowedOrigins:   append([]string(nil), opts.AllowedOrigins...),
		MaxConnections:   opts.MaxConnections,
		CapacityRetry:    opts.CapacityRetryAfter,
		MaxMessageBytes:  opts.MaxMessageBytes,
		HandshakeTimeout: opts.HandshakeTimeout,
		ReadTimeout:      opts.ReadTimeout,
		WriteTimeout:     opts.WriteTimeout,
		PingInterval:     opts.PingInterval,
	}
	for _, cidr := range opts.TrustedProxyCIDRs {
		_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
		if err == nil {
			normalized.TrustedProxies = append(normalized.TrustedProxies, network)
		}
	}

	if normalized.MaxMessageBytes == 0 {
		normalized.MaxMessageBytes = defaultWSMaxMessageBytes
	}
	if normalized.MaxConnections == 0 {
		normalized.MaxConnections = configuration.DefaultWebSocketMaxConnections
	}
	if normalized.CapacityRetry == 0 {
		normalized.CapacityRetry = defaultWSCapacityRetry
	}
	if normalized.HandshakeTimeout == 0 {
		normalized.HandshakeTimeout = defaultWSHandshakeTimeout
	}
	if normalized.ReadTimeout == 0 {
		normalized.ReadTimeout = defaultWSReadTimeout
	}
	if normalized.WriteTimeout == 0 {
		normalized.WriteTimeout = defaultWSWriteTimeout
	}
	if normalized.PingInterval == 0 {
		normalized.PingInterval = normalized.ReadTimeout / 2
	}
	if normalized.PingInterval <= 0 {
		normalized.PingInterval = 30 * time.Second
	}

	return normalized
}

func (r *Runtime) HandleConn(w http.ResponseWriter, req *http.Request, reg Registration) {
	if !r.beginHandleConn() {
		http.Error(w, "websocket runtime is shutting down", http.StatusServiceUnavailable)
		return
	}
	defer r.handlers.Done()

	reserved, slots := r.reserveConnectionSlot()
	if !reserved {
		select {
		case <-r.ctx.Done():
			http.Error(w, "websocket runtime is shutting down", http.StatusServiceUnavailable)
		default:
			retryAfterSeconds := int64(r.options.CapacityRetry / time.Second)
			if r.options.CapacityRetry%time.Second != 0 {
				retryAfterSeconds++
			}
			if retryAfterSeconds < 1 {
				retryAfterSeconds = 1
			}
			w.Header().Set("Retry-After", strconv.FormatInt(retryAfterSeconds, 10))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("{\"code\":\"WEBSOCKET_CAPACITY_EXCEEDED\",\"message\":\"WebSocket connection capacity has been reached.\"}\n"))
			r.log().Warn("WebSocket connection rejected: capacity reached",
				"component", "ws",
				"path", reg.Path,
				"active_and_pending", slots,
				"limit", r.options.MaxConnections,
			)
		}
		return
	}
	slotOwnedByHandler := true
	defer func() {
		if slotOwnedByHandler {
			r.releaseConnectionSlot()
		}
	}()

	upgradeCtx, cancelUpgrade := context.WithCancel(req.Context())
	stopUpgradeCancellation := context.AfterFunc(r.ctx, cancelUpgrade)
	defer func() {
		stopUpgradeCancellation()
		cancelUpgrade()
	}()
	conn := r.upgradeConnection(w, req.WithContext(upgradeCtx), reg)
	if conn == nil {
		return
	}

	connID := generateConnID()
	tracked := &trackedConn{conn: conn}
	if !r.activateReservedConnection(connID, tracked) {
		_ = conn.Close()
		return
	}
	slotOwnedByHandler = false
	connCtx, cancelConn := context.WithCancel(req.Context())
	stopRuntimeCancellation := context.AfterFunc(r.ctx, cancelConn)
	defer func() {
		stopRuntimeCancellation()
		cancelConn()
		r.untrackConn(connID)
		_ = conn.Close()
	}()

	r.log().Info("WebSocket connection established",
		"component", "ws",
		"conn_id", connID,
		"path", reg.Path,
	)

	sendFn := func(messageType int, data []byte) error {
		return tracked.writeMessage(messageType, data, r.options.WriteTimeout)
	}

	done := make(chan struct{})
	defer close(done)

	go func() {
		ticker := time.NewTicker(r.options.PingInterval)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-connCtx.Done():
				return
			case <-ticker.C:
				err := tracked.ping(r.options.WriteTimeout)
				if err != nil {
					return
				}
			}
		}
	}()

	session := session{ctx: connCtx, id: connID}
	// 연결당 루프
	for {
		msgType, payload, err := conn.ReadMessage()
		if err != nil {
			r.log().Info("WebSocket connection closed",
				"component", "ws",
				"conn_id", connID,
				"path", reg.Path,
				"error", err,
			)
			return
		}

		err = r.executeMessage(session, msgType, payload, sendFn, reg.Meta, reg.Interceptors...)
		if err != nil {
			r.log().Error("WebSocket handler failed",
				"component", "ws",
				"conn_id", connID,
				"path", reg.Path,
				"error", err,
			)
			code, reason := wsadapter.CloseInternalServerErr, "handler error"
			if _, ok := validation.AsError(err); ok {
				code, reason = wsadapter.ClosePolicyViolation, "invalid message"
			}
			_ = tracked.writeClose(
				code, reason,
				r.options.WriteTimeout,
			)
			return
		}
	}
}

func (r *Runtime) upgradeConnection(w http.ResponseWriter, req *http.Request, reg Registration) wsadapter.Connection {
	if err := r.beforeUpgrade(req.Context(), newWebSocketRequestSnapshot(req), reg); err != nil {
		writeHandshakeRejection(w, err)
		r.log().Warn("WebSocket handshake rejected",
			"component", "ws",
			"path", reg.Path,
			"error", err,
		)
		return nil
	}

	if req.Context().Err() != nil || r.ctx.Err() != nil {
		http.Error(w, "websocket runtime is shutting down", http.StatusServiceUnavailable)
		return nil
	}
	if !isAllowedWebSocketOriginWithTrustedProxies(req, r.options.AllowedOrigins, r.options.TrustedProxies) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return nil
	}
	conn, err := r.adapter.Upgrade(w, req)
	if err != nil {
		if wsadapter.ValidateConnection(conn) == nil {
			_ = conn.Close()
		}
		r.log().Error("WebSocket upgrade failed",
			"component", "ws",
			"path", reg.Path,
			"error", err,
		)
		return nil
	}
	if err := wsadapter.ValidateConnection(conn); err != nil {
		r.log().Error("WebSocket upgrade failed",
			"component", "ws",
			"path", reg.Path,
			"error", err,
		)
		return nil
	}
	return conn
}

func (r *Runtime) beforeUpgrade(parent context.Context, request publicws.Handshake, reg Registration) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	for _, interceptor := range r.upgradeInterceptors {
		if err := callBeforeUpgrade(interceptor, ctx, request, reg.Meta); err != nil {
			return err
		}
	}
	for _, interceptor := range reg.UpgradeInterceptors {
		if err := callBeforeUpgrade(interceptor, ctx, request, reg.Meta); err != nil {
			return err
		}
	}
	return nil
}

func callBeforeUpgrade(interceptor core.WebSocketUpgradeInterceptor, ctx context.Context, request publicws.Handshake, meta execution.HandlerMeta) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("websocket upgrade interceptor panic: %v", recovered)
		}
	}()
	return interceptor.BeforeUpgrade(ctx, request, meta.View())
}

func writeHandshakeRejection(w http.ResponseWriter, err error) {
	status := http.StatusUnauthorized
	var httpErr *httpfailure.HTTPError
	if errors.As(err, &httpErr) {
		status = http.StatusInternalServerError
		if httpErr != nil && httpErr.Status >= 400 && httpErr.Status <= 599 {
			status = httpErr.Status
		}
	}
	http.Error(w, http.StatusText(status), status)
}

func (r *Runtime) Stop() {
	r.startStop(context.Background())
	<-r.stopDone
	if r.stopPanic != nil {
		panic(r.stopPanic)
	}
}

func (r *Runtime) StopContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("websocket stop context is nil")
	}
	r.startStop(ctx)
	select {
	case <-r.stopDone:
		return r.stopErr
	default:
	}
	select {
	case <-r.stopDone:
		return r.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) startStop(ctx context.Context) {
	r.stopOnce.Do(func() {
		r.lifecycleMu.Lock()
		r.stopping = true
		if r.cancel != nil {
			r.cancel()
		}
		r.sender.Close()
		r.lifecycleMu.Unlock()

		r.connMu.Lock()
		conns := make(map[string]*trackedConn, len(r.conns))
		for id, conn := range r.conns {
			conns[id] = conn
		}
		r.connMu.Unlock()

		r.stopDone = make(chan struct{})
		closeCtx := context.Background()
		cancelClose := func() {}
		if ctx != nil {
			if ctx.Err() != nil {
				closeCtx, cancelClose = context.WithCancel(context.Background())
				cancelClose()
			} else if end, ok := ctx.Deadline(); ok {
				closeCtx, cancelClose = context.WithDeadline(context.Background(), end)
			}
		}

		go func() {
			defer close(r.stopDone)
			defer cancelClose()

			var closing sync.WaitGroup
			panics := make(chan any, len(conns))
			for _, conn := range conns {
				closing.Add(1)
				go func(conn *trackedConn) {
					defer closing.Done()
					defer func() {
						if value := recover(); value != nil {
							panics <- value
						}
					}()
					// WriteClose가 실패하거나 panic해도 자원 해제는 시도합니다.
					defer conn.conn.Close()
					if closeCtx.Err() == nil {
						_ = conn.writeCloseContext(
							closeCtx,
							wsadapter.CloseNormalClosure, "server shutting down",
							r.options.WriteTimeout,
						)
					}
				}(conn)
			}
			closing.Wait()
			close(panics)
			var stopErr error
			for value := range panics {
				if r.stopPanic == nil {
					r.stopPanic = value
				}
				if cause, ok := value.(error); ok {
					stopErr = errors.Join(stopErr, fmt.Errorf("websocket connection cleanup panicked: %w", cause))
				} else {
					stopErr = errors.Join(stopErr, fmt.Errorf("websocket connection cleanup panicked: %v", value))
				}
			}
			r.stopErr = stopErr

			r.handlers.Wait()
			r.log().Info("WebSocket runtime stopped", "component", "ws")
		}()
	})
}

func (r *Runtime) beginHandleConn() bool {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.stopping {
		return false
	}
	r.started = true
	r.handlers.Add(1)
	return true
}

func (r *Runtime) reserveConnectionSlot() (bool, int) {
	r.connMu.Lock()
	defer r.connMu.Unlock()

	select {
	case <-r.ctx.Done():
		return false, r.connectionSlots
	default:
		if r.options.MaxConnections > 0 && r.connectionSlots >= r.options.MaxConnections {
			return false, r.connectionSlots
		}
		r.connectionSlots++
		return true, r.connectionSlots
	}
}

func (r *Runtime) activateReservedConnection(connID string, conn *trackedConn) bool {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	select {
	case <-r.ctx.Done():
		return false
	default:
		r.conns[connID] = conn
		r.sender.add(connID, conn)
		return true
	}
}

func (r *Runtime) releaseConnectionSlot() {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	if r.connectionSlots > 0 {
		r.connectionSlots--
	}
}

func (r *Runtime) untrackConn(connID string) {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	if _, ok := r.conns[connID]; ok {
		delete(r.conns, connID)
		r.sender.remove(connID)
		if r.connectionSlots > 0 {
			r.connectionSlots--
		}
	}
}

func isAllowedWebSocketOriginWithTrustedProxies(req *http.Request, allowedOrigins []string, trustedProxies []*net.IPNet) bool {
	origin := req.Header.Get("Origin")
	if origin == "" {
		return true
	}

	for _, allowed := range allowedOrigins {
		if allowed == "*" || allowed == origin {
			return true
		}
	}

	if len(allowedOrigins) > 0 {
		return false
	}

	originURL, err := url.Parse(origin)
	if err != nil {
		return false
	}

	if !strings.EqualFold(originURL.Host, req.Host) {
		return false
	}

	requestScheme := "http"
	if req.TLS != nil {
		requestScheme = "https"
	} else if forwardedScheme := trustedForwardedScheme(req, trustedProxies); forwardedScheme != "" {
		requestScheme = forwardedScheme
	}
	return strings.EqualFold(originURL.Scheme, requestScheme)
}

func trustedForwardedScheme(req *http.Request, trustedProxies []*net.IPNet) string {
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		host = req.RemoteAddr
	}
	peerIP := net.ParseIP(strings.TrimSpace(host))
	if peerIP == nil {
		return ""
	}
	trusted := false
	for _, network := range trustedProxies {
		if network != nil && network.Contains(peerIP) {
			trusted = true
			break
		}
	}
	if !trusted {
		return ""
	}

	for _, forwarded := range req.Header.Values("Forwarded") {
		firstHop := strings.SplitN(forwarded, ",", 2)[0]
		for _, parameter := range strings.Split(firstHop, ";") {
			name, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(name, "proto") {
				if scheme := normalizedForwardedScheme(value); scheme != "" {
					return scheme
				}
			}
		}
	}

	if forwardedProto := req.Header.Get("X-Forwarded-Proto"); forwardedProto != "" {
		return normalizedForwardedScheme(strings.SplitN(forwardedProto, ",", 2)[0])
	}
	return ""
}

func normalizedForwardedScheme(value string) string {
	scheme := strings.ToLower(strings.Trim(strings.TrimSpace(value), `"`))
	if scheme == "http" || scheme == "https" {
		return scheme
	}
	return ""
}

func (c *trackedConn) lock(ctx context.Context) error {
	c.gateOnce.Do(func() { c.gate = make(chan struct{}, 1) })
	select {
	case c.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *trackedConn) unlock() { <-c.gate }
func (c *trackedConn) writeMessageContext(ctx context.Context, kind int, data []byte, timeout time.Duration) error {
	if err := c.lock(ctx); err != nil {
		return err
	}
	defer c.unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := writeDeadline(timeout)
	if end, ok := ctx.Deadline(); ok && (deadline.IsZero() || end.Before(deadline)) {
		deadline = end
	}
	err := c.conn.WriteMessage(kind, data, deadline)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// UseSender connects the application sender before any connections are accepted.
func (r *Runtime) UseSender(sender *Sender) {
	sender.mu.Lock()
	sender.timeout = r.options.WriteTimeout
	sender.mu.Unlock()
	r.sender = sender
}

// UseValidator configures message binding before any connection handlers start.
func (r *Runtime) UseValidator(v validation.Validator) {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.stopping || r.started {
		panic("ws: configure validator before accepting connections")
	}
	r.argumentResolvers = wsresolver.Resolvers(v)
}

// UseLogger configures the structured logger used by the WebSocket runtime.
func (r *Runtime) UseLogger(logger *slog.Logger) {
	r.logger.Store(logger)
}

func (r *Runtime) log() *slog.Logger {
	if logger := r.logger.Load(); logger != nil {
		return logger
	}
	return slog.Default()
}
