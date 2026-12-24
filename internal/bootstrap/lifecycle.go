package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/NARUBROWN/spine/contract/description"
	adapter "github.com/NARUBROWN/spine/contract/http"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/endpoint"
	"github.com/NARUBROWN/spine/internal/event/consumer"
	"github.com/NARUBROWN/spine/internal/ws"
)

var ErrInvalidContext = errors.New("context must not be nil")

type consumerRuntime struct {
	name    string
	runtime *consumer.Runtime
}

type publisherCloser struct {
	name  string
	close func(context.Context) error
}

// Application은 준비가 성공한 자원만 보관하고 공통 정리 순서를 관리합니다.
type Application struct {
	config          Config
	logger          *slog.Logger
	description     description.HTTP
	descriptionOnce sync.Once
	descriptionErr  error
	server          adapter.HTTPAdapter
	listener        *managedHTTPListener
	wsRuntime       *ws.Runtime
	wsSender        *ws.Sender
	consumers       []consumerRuntime
	transports      []core.CustomTransport
	publishers      []publisherCloser
	shutdownHooks   []func(context.Context) error
	stopPublishing  func()
	closeOnce       sync.Once
	closeDone       chan struct{}
	closeErr        error
}

func (a *Application) log() *slog.Logger {
	return resolveLogger(a.logger)
}

func (a *Application) HTTPAdapter() adapter.HTTPAdapter { return a.server }

func (a *Application) shutdownTimeout() time.Duration {
	if a.config.ShutdownTimeout > 0 {
		return a.config.ShutdownTimeout
	}
	return 10 * time.Second
}

func (a *Application) closeWithTimeout() error {
	ctx, cancel := context.WithTimeout(context.Background(), a.shutdownTimeout())
	defer cancel()
	return a.Close(ctx)
}

// Close는 정리를 한 번 시작하고 각 호출의 context로 완료를 기다립니다.
// 첫 호출의 취소를 정리 작업에 전파하지 않아 진행 중인 요청의 자원을 보존합니다.
func (a *Application) Close(ctx context.Context) error {
	if isNilHTTPValue(ctx) {
		return ErrInvalidContext
	}
	a.closeOnce.Do(func() {
		if a.server != nil {
			a.server.StopAccepting()
		}
		go a.closeResources(time.Now().Add(a.shutdownTimeout()))
	})
	select {
	case <-a.closeDone:
		return a.closeErr
	default:
	}
	select {
	case <-a.closeDone:
		return a.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

const (
	shutdownWeightWebSocket     = 2
	shutdownWeightHTTP          = 4
	shutdownWeightConsumers     = 4
	shutdownWeightTransports    = 3
	shutdownWeightShutdownHooks = 3
	shutdownWeightPublishers    = 1

	maxPublisherOnlyShutdownReserve = 500 * time.Millisecond
)

func (a *Application) shutdownTotalWeight() int {
	total := 0
	if a.wsRuntime != nil {
		total += shutdownWeightWebSocket
	}
	if a.server != nil {
		total += shutdownWeightHTTP
	}
	if len(a.consumers) > 0 {
		total += shutdownWeightConsumers
	}
	if len(a.transports) > 0 {
		total += shutdownWeightTransports
	}
	if len(a.shutdownHooks) > 0 {
		total += shutdownWeightShutdownHooks
	}
	if len(a.publishers) > 0 {
		total += shutdownWeightPublishers
	}
	return total
}

func shutdownPhaseDeadline(deadline time.Time, phaseWeight, remainingWeight int) time.Time {
	if remainingWeight <= phaseWeight || phaseWeight <= 0 {
		return deadline
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return deadline
	}
	share := time.Duration(int64(remaining) * int64(phaseWeight) / int64(remainingWeight))
	// Publisher-only tail cleanup needs a bounded reserve rather than taking a
	// multi-second slice away from a long HTTP or Kafka consumer drain.
	if remainingWeight-phaseWeight == shutdownWeightPublishers {
		reserve := remaining - share
		if reserve > maxPublisherOnlyShutdownReserve {
			share = remaining - maxPublisherOnlyShutdownReserve
		}
	}
	if share <= 0 {
		return deadline
	}
	phaseDeadline := time.Now().Add(share)
	if phaseDeadline.After(deadline) {
		return deadline
	}
	return phaseDeadline
}

func shutdownPhaseContext(deadline time.Time, phaseWeight, remainingWeight int) (context.Context, context.CancelFunc) {
	return context.WithDeadline(context.Background(), shutdownPhaseDeadline(deadline, phaseWeight, remainingWeight))
}

func (a *Application) closeResources(deadline time.Time) {
	defer close(a.closeDone)
	step := func(name string, close func() error) {
		if err := closeResource(name, close); err != nil {
			a.closeErr = errors.Join(a.closeErr, err)
			a.log().Error("resource cleanup failed", "component", "bootstrap", "resource", name, "error", err)
		}
	}
	remainingWeight := a.shutdownTotalWeight()
	if a.wsSender != nil {
		a.wsSender.Close()
	}
	if a.wsRuntime != nil {
		wsCtx, cancelWS := shutdownPhaseContext(deadline, shutdownWeightWebSocket, remainingWeight)
		step("WebSocket runtime", func() error { return a.wsRuntime.StopContext(wsCtx) })
		cancelWS()
		remainingWeight -= shutdownWeightWebSocket
	}
	if a.server != nil {
		httpCtx, cancelHTTP := shutdownPhaseContext(deadline, shutdownWeightHTTP, remainingWeight)
		step("HTTP adapter", func() error { return a.server.Shutdown(httpCtx) })
		cancelHTTP()
		remainingWeight -= shutdownWeightHTTP
	}
	if a.listener != nil {
		step("HTTP listener", a.listener.Close)
	}
	if len(a.consumers) > 0 {
		phaseDeadline := shutdownPhaseDeadline(deadline, shutdownWeightConsumers, remainingWeight)
		for i := len(a.consumers) - 1; i >= 0; i-- {
			runtime := a.consumers[i]
			consumerCtx, cancelConsumer := shutdownPhaseContext(phaseDeadline, 1, i+1)
			step(runtime.name+" consumer", func() error { return runtime.runtime.StopContext(consumerCtx) })
			cancelConsumer()
		}
		remainingWeight -= shutdownWeightConsumers
	}
	if len(a.transports) > 0 {
		phaseDeadline := shutdownPhaseDeadline(deadline, shutdownWeightTransports, remainingWeight)
		for i := len(a.transports) - 1; i >= 0; i-- {
			transport := a.transports[i]
			transportCtx, cancelTransport := shutdownPhaseContext(phaseDeadline, 1, i+1)
			step("custom transport", func() error { return transport.Stop(transportCtx) })
			cancelTransport()
		}
		remainingWeight -= shutdownWeightTransports
	}
	if len(a.shutdownHooks) > 0 {
		phaseDeadline := shutdownPhaseDeadline(deadline, shutdownWeightShutdownHooks, remainingWeight)
		for index, hook := range a.shutdownHooks {
			hookCtx, cancelHook := shutdownPhaseContext(phaseDeadline, 1, len(a.shutdownHooks)-index)
			step(fmt.Sprintf("shutdown hook[%d]", index), func() error { return hook(hookCtx) })
			cancelHook()
		}
		remainingWeight -= shutdownWeightShutdownHooks
	}
	if a.stopPublishing != nil {
		a.stopPublishing()
	}
	if len(a.publishers) > 0 {
		phaseDeadline := shutdownPhaseDeadline(deadline, shutdownWeightPublishers, remainingWeight)
		for i := len(a.publishers) - 1; i >= 0; i-- {
			publisher := a.publishers[i]
			pubCtx, cancelPub := shutdownPhaseContext(phaseDeadline, 1, i+1)
			step(publisher.name+" publisher", func() error { return publisher.close(pubCtx) })
			cancelPub()
		}
		remainingWeight -= shutdownWeightPublishers
	}
}

// 정리 콜백 하나의 패닉이 다른 자원 회수를 생략하거나 소유 고루틴을 중단하지 않게 합니다.
func closeResource(name string, close func() error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("%s cleanup panicked: %v", name, value)
		}
	}()
	if err = close(); err != nil {
		return fmt.Errorf("%s cleanup failed: %w", name, err)
	}
	return nil
}

// DescribeHTTP는 준비 시 고정한 등록에서 명세를 한 번 만들고 독립 복사본을 반환합니다.
func (a *Application) DescribeHTTP() (description.HTTP, error) {
	a.descriptionOnce.Do(func() {
		a.description, a.descriptionErr = endpoint.Describe(a.config.Routes, a.config.HTTP, a.config.Validator)
	})
	if a.descriptionErr != nil {
		return description.HTTP{}, a.descriptionErr
	}
	data, err := json.Marshal(a.description)
	if err != nil {
		return description.HTTP{}, err
	}
	var result description.HTTP
	err = json.Unmarshal(data, &result)
	return result, err
}
