package publish_test

import (
	"github.com/NARUBROWN/spine/pkg/event/publish"
	"testing"
	"time"
)

func TestMetadataOptionSnapshotsInputAndEachApplication(t *testing.T) {
	input := map[string]string{"trace": "original"}
	option := publish.WithMetadata(input)
	input["trace"] = "changed"
	var first, second publish.Options
	option(&first)
	first.Metadata["trace"] = "changed again"
	option(&second)
	if second.Metadata["trace"] != "original" {
		t.Fatal("metadata was shared")
	}
	at := time.Unix(123, 0)
	publish.WithOccurredAt(at)(&second)
	publish.WithMessageID("42")(&second)
	if second.MessageID != "42" || !second.OccurredAt.Equal(at) {
		t.Fatal("outbox options changed")
	}
}

func TestWithAdaptersSnapshotsInputAndOverridesPrevious(t *testing.T) {
	input := []string{"kafka", "rabbitmq"}
	option := publish.WithAdapters(input...)
	input[0] = "mutated"

	var first, second publish.Options
	option(&first)
	first.Adapters[0] = "changed again"
	option(&second)

	if len(second.Adapters) != 2 || second.Adapters[0] != "kafka" || second.Adapters[1] != "rabbitmq" {
		t.Fatalf("adapters slice was shared: %v", second.Adapters)
	}

	publish.WithAdapters("nats")(&second)
	if len(second.Adapters) != 1 || second.Adapters[0] != "nats" {
		t.Fatalf("later WithAdapters did not override earlier value: %v", second.Adapters)
	}

	publish.WithAdapters()(&second)
	if len(second.Adapters) != 0 {
		t.Fatalf("empty WithAdapters did not clear previous selection: %v", second.Adapters)
	}
}
