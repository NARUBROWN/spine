package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
)

type publishSyncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *publishSyncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *publishSyncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPlatformPublisherSetLoggerRoutesCleanupFailureLogs(t *testing.T) {
	var logBuf publishSyncLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	cleanupErr := errors.New("broker close timeout")
	native := &nativePublisherStub{
		closeErr: cleanupErr,
		send:     func(eventadapter.Message) error { return nil },
	}
	p := NewPlatformPublisher(platformFactoryStub{
		create: func(context.Context) (eventadapter.Publisher, error) { return native, nil },
	}, native)
	p.SetLogger(logger)

	if err := p.Close(context.Background()); !errors.Is(err, cleanupErr) {
		t.Fatalf("expected cleanup error %v, got %v", cleanupErr, err)
	}

	raw := strings.TrimSpace(logBuf.String())
	if raw == "" {
		t.Fatal("expected cleanup failure log in custom logger")
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatalf("failed to decode JSON log line %q: %v", raw, err)
	}
	if rec["level"] != "ERROR" || rec["component"] != "event_publisher" {
		t.Fatalf("unexpected log record metadata: %+v", rec)
	}
	if !strings.Contains(rec["error"].(string), "broker close timeout") {
		t.Fatalf("expected error message in log record: %+v", rec)
	}
}
