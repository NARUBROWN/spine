package consumer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NARUBROWN/spine/internal/container"
	"github.com/NARUBROWN/spine/internal/invoker"
)

type consumerSyncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *consumerSyncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *consumerSyncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type loggingConsumerController struct{}

func (*loggingConsumerController) Handle([]byte) error {
	return errors.New("consumer processing boom")
}

func decodeConsumerJSONLogs(t *testing.T, raw string) []map[string]any {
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

func TestRuntimeSetLoggerRoutesConsumerLogs(t *testing.T) {
	var logBuf consumerSyncLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	registry := NewRegistry()
	if err := registry.Register("orders.created", (*loggingConsumerController).Handle); err != nil {
		t.Fatal(err)
	}

	ctr := container.New()
	if err := ctr.RegisterConstructor(func() *loggingConsumerController { return &loggingConsumerController{} }); err != nil {
		t.Fatal(err)
	}

	nacked := make(chan struct{}, 1)
	msg := &Message{EventName: "orders.created", Payload: []byte(`{"id":1}`)}
	msg.SetNackHandler(func() error {
		nacked <- struct{}{}
		return nil
	})

	rt := NewRuntime(registry, &runtimeTestFactory{reader: &runtimeTestReader{msg: msg}}, invoker.NewInvoker(ctr), nil)
	rt.SetLogger(logger)

	ctx, cancel := context.WithCancel(context.Background())
	rt.Start(ctx)

	select {
	case <-nacked:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for consumer message nack")
	}

	cancel()
	if err := rt.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	records := decodeConsumerJSONLogs(t, logBuf.String())
	var sawStart, sawHandlerErr, sawStopped bool
	for _, rec := range records {
		if rec["component"] != "event_consumer" {
			t.Fatalf("expected component=event_consumer, got %+v", rec)
		}
		switch rec["msg"] {
		case "starting event consumer":
			if rec["level"] == "INFO" && rec["topic"] == "orders.created" {
				sawStart = true
			}
		case "consumer handler execution failed":
			if rec["level"] == "ERROR" && rec["topic"] == "orders.created" && strings.Contains(rec["error"].(string), "consumer processing boom") {
				sawHandlerErr = true
			}
		case "all event consumers stopped":
			if rec["level"] == "INFO" {
				sawStopped = true
			}
		}
	}
	if !sawStart || !sawHandlerErr || !sawStopped {
		t.Fatalf("missing expected consumer structured logs (start=%v handlerErr=%v stopped=%v):\n%s",
			sawStart, sawHandlerErr, sawStopped, logBuf.String())
	}
}
