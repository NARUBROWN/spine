package spine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/NARUBROWN/spine/pkg/boot"
)

func TestAppLoggerRegistrationPreflight(t *testing.T) {
	var buf bytes.Buffer
	customLogger := slog.New(slog.NewJSONHandler(&buf, nil))

	for _, application := range []App{New(), New(WithLogger(customLogger))} {
		if err := application.Validate(boot.Options{}); err != nil {
			t.Fatalf("omitting WithLogger or passing a non-nil logger must pass Validate: %v", err)
		}
	}

	nilLoggerApp := New(WithLogger(nil))
	assertLoggerNilIssue := func(t *testing.T, err error) {
		t.Helper()
		var cfgErr *boot.ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("expected *boot.ConfigError, got: %v", err)
		}
		found := false
		for _, issue := range cfgErr.Issues {
			if issue.Code == "LOGGER_NIL" && issue.Path == "Logger" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected LOGGER_NIL issue for Path=Logger, got: %+v", cfgErr.Issues)
		}
	}

	assertLoggerNilIssue(t, nilLoggerApp.Validate(boot.Options{}))

	prepared, err := nilLoggerApp.Prepare(context.Background(), boot.Options{})
	if prepared != nil {
		t.Fatalf("Prepare with nil logger must not return a PreparedApplication")
	}
	assertLoggerNilIssue(t, err)

	assertLoggerNilIssue(t, nilLoggerApp.RunContext(context.Background(), boot.Options{}))
}
