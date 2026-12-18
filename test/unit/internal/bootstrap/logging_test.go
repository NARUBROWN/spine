package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	httpcontract "github.com/NARUBROWN/spine/contract/http"
	"github.com/NARUBROWN/spine/internal/configuration"
	spineRouter "github.com/NARUBROWN/spine/internal/router"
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

func decodeBootstrapJSONLogs(t *testing.T, raw string) []map[string]any {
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

func TestValidateRejectsExplicitNilLogger(t *testing.T) {
	err := Validate(Config{Logger: nil, LoggerConfigured: true})
	var cfgErr *configuration.ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("expected *configuration.ConfigError, got: %v", err)
	}
	found := false
	for _, issue := range cfgErr.Issues {
		if issue.Code == "LOGGER_NIL" && issue.Path == "Logger" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected LOGGER_NIL issue, got: %+v", cfgErr.Issues)
	}
}

func TestRunContextDisableBannerAndCustomLogger(t *testing.T) {
	t.Run("disable_banner_suppresses_output_and_uses_custom_logger", func(t *testing.T) {
		var bannerBuf bytes.Buffer
		prevWriter := bannerWriter
		bannerWriter = &bannerBuf
		t.Cleanup(func() { bannerWriter = prevWriter })

		var logBuf syncLogBuffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

		if err := RunContext(context.Background(), Config{
			DisableBanner:    true,
			Logger:           logger,
			LoggerConfigured: true,
		}); err != nil {
			t.Fatalf("RunContext failed: %v", err)
		}
		if bannerBuf.Len() != 0 {
			t.Fatalf("expected banner output to be suppressed, got %q", bannerBuf.String())
		}
		records := decodeBootstrapJSONLogs(t, logBuf.String())
		if len(records) == 0 {
			t.Fatal("expected bootstrap logs to flow through custom logger")
		}
		foundInit := false
		for _, rec := range records {
			if rec["component"] == "bootstrap" && rec["msg"] == "initializing container" {
				foundInit = true
				break
			}
		}
		if !foundInit {
			t.Fatalf("expected initializing container log in custom logger, got: %+v", records)
		}
	})

	t.Run("banner_enabled_by_default_prints_banner_and_logs_version", func(t *testing.T) {
		var bannerBuf bytes.Buffer
		prevWriter := bannerWriter
		bannerWriter = &bannerBuf
		t.Cleanup(func() { bannerWriter = prevWriter })

		var logBuf syncLogBuffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

		if err := RunContext(context.Background(), Config{
			DisableBanner:    false,
			Logger:           logger,
			LoggerConfigured: true,
		}); err != nil {
			t.Fatalf("RunContext failed: %v", err)
		}
		if bannerBuf.String() != spineBanner {
			t.Fatalf("expected spineBanner output, got %q", bannerBuf.String())
		}
		records := decodeBootstrapJSONLogs(t, logBuf.String())
		foundVersion := false
		for _, rec := range records {
			if rec["component"] == "bootstrap" && rec["msg"] == "Spine version" && rec["version"] != "" {
				foundVersion = true
				break
			}
		}
		if !foundVersion {
			t.Fatalf("expected Spine version log via custom logger, got: %+v", records)
		}
	})
}

type panicBootstrapController struct{}

func (*panicBootstrapController) Boom() string {
	panic("bootstrap handler boom")
}

type captureHTTPFactory struct {
	execute func(httpcontract.HTTPContext) error
}

func (*captureHTTPFactory) Capabilities() httpcontract.Capabilities {
	return httpcontract.Capabilities{ContractVersion: httpcontract.ContractVersion}
}

func (f *captureHTTPFactory) New(cfg httpcontract.Config) (httpcontract.HTTPAdapter, error) {
	f.execute = cfg.Execute
	return &noopHTTPAdapter{}, nil
}

type noopHTTPAdapter struct{}

func (*noopHTTPAdapter) Serve(net.Listener, ...httpcontract.ServeOption) error {
	return httpcontract.ErrServerClosed
}
func (*noopHTTPAdapter) StopAccepting()                 {}
func (*noopHTTPAdapter) Shutdown(context.Context) error { return nil }

type stubHTTPContext struct {
	method string
	path   string
	writer *stubHTTPWriter
}

func (c *stubHTTPContext) Context() context.Context     { return context.Background() }
func (c *stubHTTPContext) Method() string               { return c.method }
func (c *stubHTTPContext) RawPath() string              { return c.path }
func (c *stubHTTPContext) RawQuery() string             { return "" }
func (c *stubHTTPContext) Header(string) string         { return "" }
func (c *stubHTTPContext) Headers() map[string][]string { return nil }
func (c *stubHTTPContext) Body() io.Reader              { return strings.NewReader("") }
func (c *stubHTTPContext) Writer() httpcontract.ResponseWriter {
	return c.writer
}

type stubHTTPWriter struct {
	committed bool
	status    int
	body      json.RawMessage
}

func (w *stubHTTPWriter) SetHeader(string, string) {}
func (w *stubHTTPWriter) AddHeader(string, string) {}
func (w *stubHTTPWriter) IsCommitted() bool        { return w.committed }
func (w *stubHTTPWriter) WriteStatus(status int) error {
	w.committed = true
	w.status = status
	return nil
}
func (w *stubHTTPWriter) WriteJSON(status int, body json.RawMessage) error {
	w.committed = true
	w.status = status
	w.body = append([]byte(nil), body...)
	return nil
}
func (w *stubHTTPWriter) WriteString(status int, _ string) error {
	w.committed = true
	w.status = status
	return nil
}
func (w *stubHTTPWriter) WriteBytes(status int, _ []byte) error {
	w.committed = true
	w.status = status
	return nil
}

func TestPrepareWiresCustomLoggerToHTTPPipeline(t *testing.T) {
	var logBuf syncLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	factory := &captureHTTPFactory{}

	app, err := Prepare(context.Background(), Config{
		Constructors: []any{func() *panicBootstrapController { return &panicBootstrapController{} }},
		Routes: []spineRouter.RouteSpec{
			{Method: http.MethodGet, Path: "/boom", Handler: (*panicBootstrapController).Boom},
		},
		HTTP:               &configuration.HTTPOptions{},
		HTTPAdapterFactory: factory,
		Logger:             logger,
		LoggerConfigured:   true,
	})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })

	writer := &stubHTTPWriter{}
	_ = factory.execute(&stubHTTPContext{method: http.MethodGet, path: "/boom", writer: writer})

	if writer.status != http.StatusInternalServerError {
		t.Fatalf("expected 500 response, got %d", writer.status)
	}
	if string(writer.body) != `{"message":"Internal server error"}` {
		t.Fatalf("unexpected client response body: %s", string(writer.body))
	}

	records := decodeBootstrapJSONLogs(t, logBuf.String())
	foundPanic := false
	for _, rec := range records {
		if rec["level"] == "ERROR" && rec["panic"] == true && rec["path"] == "/boom" {
			if stack, ok := rec["stack"].(string); ok && strings.Contains(stack, "goroutine ") && strings.Contains(rec["error"].(string), "bootstrap handler boom") {
				foundPanic = true
				break
			}
		}
	}
	if !foundPanic {
		t.Fatalf("expected pipeline panic ERROR log in custom logger, got: %s", logBuf.String())
	}
}
