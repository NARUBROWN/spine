package configuration

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
)

// ConsumerFailureKind classifies why processing a delivered consumer message failed.
type ConsumerFailureKind string

const (
	// ConsumerFailureDecode indicates the message payload could not be decoded into handler parameters.
	ConsumerFailureDecode ConsumerFailureKind = "decode"
	// ConsumerFailureValidation indicates DTO validation failed before handler invocation.
	ConsumerFailureValidation ConsumerFailureKind = "validation"
	// ConsumerFailureExecution indicates handler invocation or execution returned an error.
	ConsumerFailureExecution ConsumerFailureKind = "execution"
	// ConsumerFailurePanic indicates message processing panicked and was recovered by the runtime.
	ConsumerFailurePanic ConsumerFailureKind = "panic"
)

// ConsumerFailureAction controls how the consumer runtime settles a failed delivery.
type ConsumerFailureAction int

const (
	// ConsumerFailureNack negatively acknowledges the delivery for redelivery (default).
	ConsumerFailureNack ConsumerFailureAction = iota
	// ConsumerFailureAck acknowledges the delivery (for example after logging or forwarding to a DLQ)
	// so the consumer advances past a poison message without rejoining or tight-looping.
	ConsumerFailureAck
)

// ConsumerFailure describes a message processing failure passed to ConsumerFailureHandler.
type ConsumerFailure struct {
	Topic               string
	EventName           string
	Payload             []byte
	Metadata            map[string]string
	Kind                ConsumerFailureKind
	Err                 error
	ConsecutiveFailures int
}

// ConsumerFailureHandler inspects a failed consumer delivery and decides whether
// the runtime should Nack (redeliver) or Ack (quarantine/skip) the message.
type ConsumerFailureHandler func(ctx context.Context, failure ConsumerFailure) ConsumerFailureAction

// EventOptions는 브로커와 무관한 이벤트 실행 정책입니다.
type EventOptions struct {
	ConsumerRetry         ConsumerRetryOptions
	PublisherErrorHistory CleanupErrorHistoryOptions
	ConsumerErrorHistory  CleanupErrorHistoryOptions
	// SettlementTimeout은 처리 결과를 확인하는 Ack/Nack의 최대 대기 시간입니다. 기본값은 5초입니다.
	SettlementTimeout time.Duration
	// ConsumerFailureHandler는 메시지 디코드, 검증, 실행, 패닉 실패 시 ACK/NACK 결정을 제어합니다.
	// nil이면 모든 실패를 NACK 처리합니다.
	ConsumerFailureHandler ConsumerFailureHandler
	// PublishDestinations는 이 어댑터로 라우팅할 논리 이벤트 목적지 목록입니다.
	// 비어 있으면 어댑터가 contract/event.DestinationSource를 구현한 경우 그 목록을 사용하고,
	// 둘 다 비어 있으면 모든 목적지를 받는 와일드카드로 동작합니다.
	PublishDestinations []string
}

// ValidatePublishDestinations validates per-adapter publish destination routing rules.
func ValidatePublishDestinations(destinations []string, prefix string) []ConfigIssue {
	var issues []ConfigIssue
	seen := make(map[string]struct{}, len(destinations))
	for i, destination := range destinations {
		itemPath := fmt.Sprintf("%s[%d]", prefix, i)
		if prefix == "" {
			itemPath = fmt.Sprintf("[%d]", i)
		}
		if strings.TrimSpace(destination) == "" {
			issues = append(issues, ConfigIssue{
				Path:    itemPath,
				Code:    "EVENT_PUBLISH_DESTINATION_INVALID",
				Message: "Publish destination cannot be empty.",
				Hint:    "Provide a non-empty logical destination name.",
			})
			continue
		}
		if _, exists := seen[destination]; exists {
			issues = append(issues, ConfigIssue{
				Path:    itemPath,
				Code:    "EVENT_PUBLISH_DESTINATION_DUPLICATE",
				Message: fmt.Sprintf("Publish destination %q is listed more than once.", destination),
				Hint:    "List each logical publish destination only once per adapter.",
			})
			continue
		}
		seen[destination] = struct{}{}
	}
	return issues
}

const (
	DefaultCleanupErrorHistoryMaxEntries = 32
	DefaultCleanupErrorHistoryMaxAge     = time.Hour
)

// CleanupErrorHistoryOptions는 실제 자원 정리 실패를 보관하는 한도입니다.
// 0은 기본값(최근 32건, 최대 1시간)을 사용하며 음수는 허용하지 않습니다.
// 건수와 기간 중 먼저 도달한 한도를 적용합니다. 이미 반환한 종료 결과는 바꾸지 않습니다.
type CleanupErrorHistoryOptions struct {
	MaxEntries int
	MaxAge     time.Duration
}

func ValidateCleanupHistory(o CleanupErrorHistoryOptions, prefix string) []ConfigIssue {
	var issues []ConfigIssue
	if o.MaxEntries < 0 {
		issues = append(issues, ConfigIssue{configPath(prefix, "MaxEntries"), "EVENT_CLEANUP_HISTORY_MAX_ENTRIES_INVALID", "Cleanup error history size cannot be negative.", "Use zero for the default or a positive count."})
	}
	if o.MaxAge < 0 {
		issues = append(issues, ConfigIssue{configPath(prefix, "MaxAge"), "EVENT_CLEANUP_HISTORY_MAX_AGE_INVALID", "Cleanup error retention cannot be negative.", "Use zero for the default or a positive duration."})
	}
	return issues
}

// ConsumerRetryOptions는 Reader 오류 또는 실패한 ACK/NACK 뒤 전송 계층을 다시 연결하는 방식을 제어합니다.
// 별도로 지정하지 않으면 안전한 기본값인 최초 지연 100ms, 최대 지연 5초,
// 배수 2, 지터 20%, 무제한 재시도를 사용합니다.
type ConsumerRetryOptions struct {
	InitialDelay time.Duration
	MaxDelay     time.Duration
	Multiplier   float64
	Jitter       float64
	MaxAttempts  int
}

func ValidateConsumerRetry(o ConsumerRetryOptions, prefix string) []ConfigIssue {
	var issues []ConfigIssue
	if o.InitialDelay < 0 {
		issues = append(issues, ConfigIssue{configPath(prefix, "InitialDelay"), "CONSUMER_RETRY_INITIAL_DELAY_INVALID", "Initial delay cannot be negative.", "Use zero for the default or a positive duration."})
	}
	if o.MaxDelay < 0 {
		issues = append(issues, ConfigIssue{configPath(prefix, "MaxDelay"), "CONSUMER_RETRY_MAX_DELAY_INVALID", "Maximum delay cannot be negative.", "Use zero for the default or a positive duration."})
	}
	if o.InitialDelay > 0 && o.MaxDelay > 0 && o.MaxDelay < o.InitialDelay {
		issues = append(issues, ConfigIssue{configPath(prefix, "MaxDelay"), "CONSUMER_RETRY_DELAY_RANGE_INVALID", "Maximum delay is shorter than the initial delay.", "Set MaxDelay greater than or equal to InitialDelay."})
	}
	if math.IsNaN(o.Multiplier) || math.IsInf(o.Multiplier, 0) || o.Multiplier < 0 || (o.Multiplier > 0 && o.Multiplier < 1) {
		issues = append(issues, ConfigIssue{configPath(prefix, "Multiplier"), "CONSUMER_RETRY_MULTIPLIER_INVALID", "Multiplier must be at least 1.", "Use zero for the default or a value of 1 or greater."})
	}
	if math.IsNaN(o.Jitter) || math.IsInf(o.Jitter, 0) || o.Jitter < 0 || o.Jitter > 1 {
		issues = append(issues, ConfigIssue{configPath(prefix, "Jitter"), "CONSUMER_RETRY_JITTER_INVALID", "Jitter must be between 0 and 1.", "Use zero for the default or a fraction such as 0.2."})
	}
	if o.MaxAttempts < 0 {
		issues = append(issues, ConfigIssue{configPath(prefix, "MaxAttempts"), "CONSUMER_RETRY_MAX_ATTEMPTS_INVALID", "Maximum attempts cannot be negative.", "Use zero for unlimited retries or a positive attempt count."})
	}
	return issues
}
