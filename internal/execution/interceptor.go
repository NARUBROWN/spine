package execution

import (
	"errors"
	"fmt"
	"runtime/debug"

	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/contextview"
)

// BeforeResponse는 사전 처리를 마친 인터셉터를 역순으로 실행합니다.
func BeforeResponse(ctx contextview.Ctx, meta HandlerMeta, interceptors []core.Interceptor, finalErr error) (error, error) {
	var lastErr error
	for i := len(interceptors) - 1; i >= 0; i-- {
		if err := callBeforeResponse(interceptors[i], ctx, meta, finalErr); err != nil {
			finalErr = errors.Join(finalErr, err)
			lastErr = err
		}
	}
	return finalErr, lastErr
}

// AfterCompletion은 완료 훅을 역순으로 실행하고 패닉을 최종 오류에 추가합니다.
func AfterCompletion(ctx contextview.Ctx, meta HandlerMeta, interceptors []core.Interceptor, finalErr error) error {
	for i := len(interceptors) - 1; i >= 0; i-- {
		if err := callAfterCompletion(interceptors[i], ctx, meta, finalErr); err != nil {
			finalErr = errors.Join(finalErr, err)
		}
	}
	return finalErr
}

func callBeforeResponse(
	interceptor core.Interceptor,
	ctx contextview.Ctx,
	meta HandlerMeta,
	executionErr error,
) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = PanicError(recovered)
		}
	}()
	return interceptor.BeforeResponse(ctx, meta.View(), executionErr)
}

func callAfterCompletion(
	interceptor core.Interceptor,
	ctx contextview.Ctx,
	meta HandlerMeta,
	executionErr error,
) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = PanicError(recovered)
		}
	}()
	interceptor.AfterCompletion(ctx, meta.View(), executionErr)
	return nil
}

type panicError struct {
	value any
	cause error
	stack []byte
}

func (e *panicError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("panic recovered: %v\n%s", e.cause, e.stack)
	}
	return fmt.Sprintf("panic recovered: %v\n%s", e.value, e.stack)
}

func (e *panicError) Unwrap() error {
	return e.cause
}

func PanicError(recovered any) error {
	stack := debug.Stack()
	if err, ok := recovered.(error); ok {
		return &panicError{value: recovered, cause: err, stack: stack}
	}
	return &panicError{value: recovered, stack: stack}
}

// IsPanicError reports whether err or any wrapped error represents a recovered panic.
func IsPanicError(err error) bool {
	var pe *panicError
	return errors.As(err, &pe) && pe != nil
}

// PanicDetails extracts the recovered panic value and stack trace from err if present.
func PanicDetails(err error) (value any, stack string, ok bool) {
	var pe *panicError
	if errors.As(err, &pe) && pe != nil {
		return pe.value, string(pe.stack), true
	}
	return nil, "", false
}
