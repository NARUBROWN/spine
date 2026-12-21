package configuration

import (
	"math"
	"testing"
	"time"
)

func TestConsumerRetryOptionsValidateEveryBound(t *testing.T) {
	if issues := ValidateConsumerRetry(ConsumerRetryOptions{}, "Events.Retry"); len(issues) != 0 {
		t.Fatal(issues)
	}
	issues := ValidateConsumerRetry(ConsumerRetryOptions{InitialDelay: 2 * time.Second, MaxDelay: time.Second, Multiplier: .5, Jitter: 1.1, MaxAttempts: -1}, "Events.Retry")
	if len(issues) != 4 {
		t.Fatalf("경계 오류를 모두 반환해야 합니다: %+v", issues)
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if issues := ValidateConsumerRetry(ConsumerRetryOptions{Multiplier: value, Jitter: value}, "Retry"); len(issues) != 2 {
			t.Fatalf("유한하지 않은 재시도 설정을 허용했습니다: %+v", issues)
		}
	}
}

func TestConfigErrorFormatting(t *testing.T) {
	err := (&ConfigError{Issues: []ConfigIssue{{Path: "EventAdapters[0].Name", Code: "EVENT_ADAPTER_NAME_INVALID", Message: "Name is required.", Hint: "Assign a name."}}}).Error()
	want := "configuration validation failed with 1 issue(s):\n- EventAdapters[0].Name [EVENT_ADAPTER_NAME_INVALID]: Name is required.\n  Hint: Assign a name."
	if err != want {
		t.Fatalf("구조화 오류 형식이 다릅니다:\n%s", err)
	}
}

func TestCleanupErrorHistoryOptionsRejectNegativeBounds(t *testing.T) {
	if issues := ValidateCleanupHistory(CleanupErrorHistoryOptions{}, "History"); len(issues) != 0 {
		t.Fatal(issues)
	}
	issues := ValidateCleanupHistory(CleanupErrorHistoryOptions{MaxEntries: -1, MaxAge: -time.Second}, "History")
	if len(issues) != 2 || issues[0].Path != "History.MaxEntries" || issues[1].Path != "History.MaxAge" {
		t.Fatal(issues)
	}
}

func TestValidatePublishDestinationsRejectsEmptyAndDuplicateEntries(t *testing.T) {
	if issues := ValidatePublishDestinations(nil, "EventAdapters[0].PublishDestinations"); len(issues) != 0 {
		t.Fatalf("unexpected issues for nil destinations: %+v", issues)
	}
	if issues := ValidatePublishDestinations([]string{"order.created", "order.completed"}, "EventAdapters[0].PublishDestinations"); len(issues) != 0 {
		t.Fatalf("unexpected issues for valid destinations: %+v", issues)
	}

	issues := ValidatePublishDestinations([]string{"order.created", " ", "", "order.created"}, "EventAdapters[0].PublishDestinations")
	if len(issues) != 3 {
		t.Fatalf("issues = %+v, want 3", issues)
	}
	if issues[0].Path != "EventAdapters[0].PublishDestinations[1]" || issues[0].Code != "EVENT_PUBLISH_DESTINATION_INVALID" {
		t.Fatalf("unexpected first issue: %+v", issues[0])
	}
	if issues[1].Path != "EventAdapters[0].PublishDestinations[2]" || issues[1].Code != "EVENT_PUBLISH_DESTINATION_INVALID" {
		t.Fatalf("unexpected second issue: %+v", issues[1])
	}
	if issues[2].Path != "EventAdapters[0].PublishDestinations[3]" || issues[2].Code != "EVENT_PUBLISH_DESTINATION_DUPLICATE" {
		t.Fatalf("unexpected third issue: %+v", issues[2])
	}
}
