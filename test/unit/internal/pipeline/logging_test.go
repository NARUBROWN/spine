package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	validation "github.com/NARUBROWN/spine/contract/validator"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/execution"
	"github.com/NARUBROWN/spine/internal/handler"
	"github.com/NARUBROWN/spine/internal/invoker"
	"github.com/NARUBROWN/spine/internal/router"
	"github.com/NARUBROWN/spine/pkg/event/publish"
	"github.com/NARUBROWN/spine/pkg/httperr"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func decodeJSONLogs(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("failed to decode JSON log line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

type panicErrorController struct {
	panicValue any
}

func (c *panicErrorController) Explode() string {
	panic(c.panicValue)
}

func TestExecute_PanicLogsErrorWithStackWithoutInterceptors(t *testing.T) {
	cases := []struct {
		name       string
		panicValue any
		wantCause  string
	}{
		{name: "string_panic", panicValue: "unexpected nil pointer", wantCause: "unexpected nil pointer"},
		{name: "error_panic", panicValue: errors.New("secret database panic"), wantCause: "secret database panic"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctr := container.New()
			if err := ctr.RegisterConstructor(func() *panicErrorController {
				return &panicErrorController{panicValue: tc.panicValue}
			}); err != nil {
				t.Fatal(err)
			}
			controllerType := reflect.TypeFor[*panicErrorController]()
			method, ok := controllerType.MethodByName("Explode")
			if !ok {
				t.Fatal("Explode method not found")
			}

			var logBuf syncLogBuffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

			p := NewPipeline(&testRouter{meta: execution.HandlerMeta{
				ControllerType: controllerType,
				Method:         method,
			}}, invoker.NewInvoker(ctr))
			p.SetLogger(logger)

			ctx := newTestExecutionContext()
			ctx.method = http.MethodPost
			ctx.path = "/orders"
			writer := &testResponseWriter{}
			ctx.SetResponseWriter(writer)

			err := p.Execute(httpTestContext(ctx))
			if err == nil || !execution.IsPanicError(err) {
				t.Fatalf("expected recovered panic error, got: %v", err)
			}
			if panicErr, ok := tc.panicValue.(error); ok && !errors.Is(err, panicErr) {
				t.Fatalf("expected wrapped panic error to preserve errors.Is: %v", err)
			}
			if writer.status != http.StatusInternalServerError || writer.writes != 1 {
				t.Fatalf("expected single 500 response, got status=%d writes=%d", writer.status, writer.writes)
			}
			if gotBody := string(writer.body.(json.RawMessage)); gotBody != `{"message":"Internal server error"}` {
				t.Fatalf("client response must not leak panic details: %s", gotBody)
			}

			records := decodeJSONLogs(t, logBuf.String())
			if len(records) != 1 {
				t.Fatalf("expected 1 error log record, got %d: %s", len(records), logBuf.String())
			}
			rec := records[0]
			if rec["level"] != "ERROR" {
				t.Fatalf("expected ERROR level, got %v", rec["level"])
			}
			if rec["msg"] != "HTTP request panicked" {
				t.Fatalf("unexpected log message: %v", rec["msg"])
			}
			if rec["method"] != http.MethodPost || rec["path"] != "/orders" {
				t.Fatalf("unexpected request attributes: method=%v path=%v", rec["method"], rec["path"])
			}
			if !strings.Contains(rec["handler"].(string), "panicErrorController.Explode") {
				t.Fatalf("unexpected handler attribute: %v", rec["handler"])
			}
			if rec["status"] != float64(http.StatusInternalServerError) {
				t.Fatalf("expected status 500, got %v", rec["status"])
			}
			if rec["panic"] != true {
				t.Fatalf("expected panic=true, got %v", rec["panic"])
			}
			if !strings.Contains(rec["error"].(string), tc.wantCause) {
				t.Fatalf("expected error attribute to contain %q, got %v", tc.wantCause, rec["error"])
			}
			stack, ok := rec["stack"].(string)
			if !ok || !strings.Contains(stack, "goroutine ") || !strings.Contains(stack, "Explode") {
				t.Fatalf("expected stack trace in log record, got %v", rec["stack"])
			}
		})
	}
}

func TestExecute_Logs5xxErrorsAndSkips4xxAndAbort(t *testing.T) {
	t.Run("unhandled_500_logs_error", func(t *testing.T) {
		var logBuf syncLogBuffer
		meta := execution.HandlerMeta{Callback: reflect.ValueOf(func() error {
			return errors.New("database connection lost")
		})}
		p := NewPipeline(&testRouter{meta: meta}, invoker.NewInvoker(container.New()))
		p.AddReturnValueHandler(&handler.ErrorReturnHandler{})
		p.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)))

		ctx := newTestExecutionContext()
		ctx.method = http.MethodGet
		ctx.path = "/users"
		writer := &testResponseWriter{}
		ctx.SetResponseWriter(writer)

		err := p.Execute(httpTestContext(ctx))
		if err == nil || !strings.Contains(err.Error(), "database connection lost") {
			t.Fatalf("unexpected execution error: %v", err)
		}
		if writer.status != http.StatusInternalServerError {
			t.Fatalf("expected status 500, got %d", writer.status)
		}
		if gotBody := string(writer.body.(json.RawMessage)); gotBody != `{"message":"Internal server error"}` {
			t.Fatalf("client response must not leak internal error: %s", gotBody)
		}

		records := decodeJSONLogs(t, logBuf.String())
		if len(records) != 1 {
			t.Fatalf("expected 1 error log record, got %d: %s", len(records), logBuf.String())
		}
		rec := records[0]
		if rec["level"] != "ERROR" || rec["status"] != float64(http.StatusInternalServerError) || rec["panic"] != false {
			t.Fatalf("unexpected log record: %+v", rec)
		}
		if !strings.Contains(rec["error"].(string), "database connection lost") {
			t.Fatalf("expected error details in log record: %+v", rec)
		}
	})

	t.Run("service_unavailable_503_logs_error", func(t *testing.T) {
		var logBuf syncLogBuffer
		meta := execution.HandlerMeta{Callback: reflect.ValueOf(func() error {
			return publish.ErrUnavailable
		})}
		p := NewPipeline(&testRouter{meta: meta}, invoker.NewInvoker(container.New()))
		p.AddReturnValueHandler(&handler.ErrorReturnHandler{})
		p.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)))

		ctx := newTestExecutionContext()
		writer := &testResponseWriter{}
		ctx.SetResponseWriter(writer)

		_ = p.Execute(httpTestContext(ctx))
		if writer.status != http.StatusServiceUnavailable {
			t.Fatalf("expected status 503, got %d", writer.status)
		}
		records := decodeJSONLogs(t, logBuf.String())
		if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["status"] != float64(http.StatusServiceUnavailable) {
			t.Fatalf("expected 503 ERROR log record, got %+v", records)
		}
	})

	expectedSilentCases := []struct {
		name       string
		routeErr   error
		handlerErr error
		preErr     error
		wantStatus int
	}{
		{name: "bad_request_400", handlerErr: httperr.BadRequest("bad input"), wantStatus: http.StatusBadRequest},
		{name: "unauthorized_401", handlerErr: httperr.Unauthorized("login required"), wantStatus: http.StatusUnauthorized},
		{name: "forbidden_403", handlerErr: &httperr.HTTPError{Status: http.StatusForbidden, Message: "denied"}, wantStatus: http.StatusForbidden},
		{name: "not_found_404", handlerErr: httperr.NotFound("missing"), wantStatus: http.StatusNotFound},
		{name: "route_not_found_404", routeErr: router.ErrRouteNotFound, wantStatus: http.StatusNotFound},
		{name: "validation_400", handlerErr: validation.NewError(validation.FieldError{Field: "/email", Rule: "required"}), wantStatus: http.StatusBadRequest},
		{name: "max_bytes_413", handlerErr: &http.MaxBytesError{Limit: 1024}, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "unsupported_media_415", handlerErr: &httperr.HTTPError{Status: http.StatusUnsupportedMediaType, Message: "unsupported"}, wantStatus: http.StatusUnsupportedMediaType},
		{name: "interceptor_abort", preErr: core.ErrAbortPipeline, wantStatus: 0},
	}

	for _, tc := range expectedSilentCases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf syncLogBuffer
			meta := execution.HandlerMeta{Callback: reflect.ValueOf(func() error { return tc.handlerErr })}
			p := NewPipeline(&testRouter{meta: meta, err: tc.routeErr}, invoker.NewInvoker(container.New()))
			p.AddReturnValueHandler(&handler.ErrorReturnHandler{})
			p.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)))
			if tc.preErr != nil {
				events := []string{}
				p.AddInterceptor(&testInterceptor{name: "abort", events: &events, preErr: tc.preErr})
			}

			ctx := newTestExecutionContext()
			writer := &testResponseWriter{}
			ctx.SetResponseWriter(writer)

			_ = p.Execute(httpTestContext(ctx))
			if writer.status != tc.wantStatus {
				t.Fatalf("expected status %d, got %d", tc.wantStatus, writer.status)
			}
			if records := decodeJSONLogs(t, logBuf.String()); len(records) != 0 {
				t.Fatalf("expected zero ERROR logs for %s, got %+v", tc.name, records)
			}
		})
	}

	t.Run("before_response_500_overrides_400_and_logs_error", func(t *testing.T) {
		var logBuf syncLogBuffer
		meta := execution.HandlerMeta{Callback: reflect.ValueOf(func() error {
			return httperr.BadRequest("bad input")
		})}
		p := NewPipeline(&testRouter{meta: meta}, invoker.NewInvoker(container.New()))
		p.AddReturnValueHandler(&handler.ErrorReturnHandler{})
		p.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)))
		events := []string{}
		p.AddInterceptor(&testInterceptor{
			name:      "tx",
			events:    &events,
			beforeErr: errors.New("tx commit failed"),
		})

		ctx := newTestExecutionContext()
		writer := &testResponseWriter{}
		ctx.SetResponseWriter(writer)

		_ = p.Execute(httpTestContext(ctx))
		if writer.status != http.StatusInternalServerError {
			t.Fatalf("expected status 500, got %d", writer.status)
		}
		records := decodeJSONLogs(t, logBuf.String())
		if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["status"] != float64(http.StatusInternalServerError) {
			t.Fatalf("expected 500 ERROR log record, got %+v", records)
		}
	})

	t.Run("before_response_401_overrides_400_without_error_log", func(t *testing.T) {
		var logBuf syncLogBuffer
		meta := execution.HandlerMeta{Callback: reflect.ValueOf(func() error {
			return httperr.BadRequest("bad input")
		})}
		p := NewPipeline(&testRouter{meta: meta}, invoker.NewInvoker(container.New()))
		p.AddReturnValueHandler(&handler.ErrorReturnHandler{})
		p.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)))
		events := []string{}
		p.AddInterceptor(&testInterceptor{
			name:      "auth",
			events:    &events,
			beforeErr: httperr.Unauthorized("denied"),
		})

		ctx := newTestExecutionContext()
		writer := &testResponseWriter{}
		ctx.SetResponseWriter(writer)

		_ = p.Execute(httpTestContext(ctx))
		if writer.status != http.StatusUnauthorized {
			t.Fatalf("expected status 401, got %d", writer.status)
		}
		if records := decodeJSONLogs(t, logBuf.String()); len(records) != 0 {
			t.Fatalf("expected zero ERROR logs for 401 override, got %+v", records)
		}
	})
}

func TestExecute_UsesDefaultLoggerWhenUnset(t *testing.T) {
	var logBuf syncLogBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	called := 0
	p, _ := newPipelineWithController(t, "Panic", &called)
	ctx := newTestExecutionContext()
	writer := &testResponseWriter{}
	ctx.SetResponseWriter(writer)

	_ = p.Execute(httpTestContext(ctx))
	records := decodeJSONLogs(t, logBuf.String())
	if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["panic"] != true {
		t.Fatalf("expected fallback to slog.Default() to record panic ERROR log, got %+v", records)
	}
}
