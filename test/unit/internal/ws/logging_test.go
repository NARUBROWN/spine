package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	wsadapter "github.com/NARUBROWN/spine/contract/websocket"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/configuration"
	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/execution"
	"github.com/NARUBROWN/spine/internal/invoker"
	pkgws "github.com/NARUBROWN/spine/pkg/ws"
)

type wsSyncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *wsSyncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *wsSyncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type wsLoggingAdapter struct {
	conn wsadapter.Connection
	err  error
}

func (a *wsLoggingAdapter) Upgrade(http.ResponseWriter, *http.Request) (wsadapter.Connection, error) {
	return a.conn, a.err
}

type wsLoggingConn struct {
	delivered bool
}

func (c *wsLoggingConn) ReadMessage() (int, []byte, error) {
	if !c.delivered {
		c.delivered = true
		return 1, []byte("hello"), nil
	}
	return 0, nil, errors.New("eof")
}
func (*wsLoggingConn) WriteMessage(int, []byte, time.Time) error { return nil }
func (*wsLoggingConn) Ping(time.Time) error                      { return nil }
func (*wsLoggingConn) WriteClose(int, string, time.Time) error   { return nil }
func (*wsLoggingConn) Close() error                              { return nil }

type wsLoggingRejectUpgrade struct{}

func (*wsLoggingRejectUpgrade) BeforeUpgrade(context.Context, pkgws.Handshake, core.HandlerMeta) error {
	return errors.New("token expired")
}

type wsLoggingController struct{}

func (*wsLoggingController) Fail([]byte) error {
	return errors.New("ws handler boom")
}

func decodeWSJSONLogs(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("failed to decode JSON log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func TestRuntimeUseLoggerRoutesLifecycleAndErrorLogs(t *testing.T) {
	var logBuf wsSyncLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	ctr := container.New()
	if err := ctr.RegisterConstructor(func() *wsLoggingController { return &wsLoggingController{} }); err != nil {
		t.Fatal(err)
	}
	controllerType := reflect.TypeFor[*wsLoggingController]()
	method, ok := controllerType.MethodByName("Fail")
	if !ok {
		t.Fatal("Fail method not found")
	}

	adapter := &wsLoggingAdapter{conn: &wsLoggingConn{}}
	rt := NewRuntime(invoker.NewInvoker(ctr), adapter, configuration.WebSocketOptions{}, nil)
	rt.UseLogger(logger)

	// 1. Trigger handshake rejection (WARN)
	rejectedReg := Registration{
		Path:                "/ws/reject",
		Meta:                execution.HandlerMeta{ControllerType: controllerType, Method: method},
		UpgradeInterceptors: []core.WebSocketUpgradeInterceptor{&wsLoggingRejectUpgrade{}},
	}
	rt.HandleConn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ws/reject", nil), rejectedReg)

	// 2. Trigger connection established (INFO) + handler failure (ERROR)
	failReg := Registration{
		Path: "/ws/fail",
		Meta: execution.HandlerMeta{ControllerType: controllerType, Method: method},
	}
	rt.HandleConn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ws/fail", nil), failReg)

	// 3. Stop runtime (INFO)
	rt.Stop()

	records := decodeWSJSONLogs(t, logBuf.String())
	var sawRejected, sawEstablished, sawHandlerErr, sawStopped bool
	for _, rec := range records {
		if rec["component"] != "ws" {
			t.Fatalf("expected component=ws, got %+v", rec)
		}
		switch rec["msg"] {
		case "WebSocket handshake rejected":
			if rec["level"] == "WARN" && rec["path"] == "/ws/reject" {
				sawRejected = true
			}
		case "WebSocket connection established":
			if rec["level"] == "INFO" && rec["path"] == "/ws/fail" && rec["conn_id"] != "" {
				sawEstablished = true
			}
		case "WebSocket handler failed":
			if rec["level"] == "ERROR" && rec["path"] == "/ws/fail" && strings.Contains(rec["error"].(string), "ws handler boom") {
				sawHandlerErr = true
			}
		case "WebSocket runtime stopped":
			if rec["level"] == "INFO" {
				sawStopped = true
			}
		}
	}
	if !sawRejected || !sawEstablished || !sawHandlerErr || !sawStopped {
		t.Fatalf("missing expected ws structured logs (rejected=%v established=%v handlerErr=%v stopped=%v):\n%s",
			sawRejected, sawEstablished, sawHandlerErr, sawStopped, logBuf.String())
	}
}
