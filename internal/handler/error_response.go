package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	httpcontract "github.com/NARUBROWN/spine/contract/http"
	"github.com/NARUBROWN/spine/internal/httpfailure"
	"github.com/NARUBROWN/spine/pkg/event/publish"
)

func classifyError(err error) (status int, message string, body json.RawMessage, invalidStatusErr error) {
	status = http.StatusInternalServerError
	message = "Internal server error"
	var httpErr *httpfailure.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		if httpErr.Status < http.StatusBadRequest || httpErr.Status > 599 {
			invalidStatusErr = fmt.Errorf("invalid HTTP error status %d", httpErr.Status)
		} else {
			status, message = httpErr.Status, httpErr.Message
		}
	} else if errors.Is(err, publish.ErrUnavailable) {
		status, message = http.StatusServiceUnavailable, publish.ErrUnavailable.Error()
	} else if validationBody, ok := ValidationErrorJSON(err); ok {
		status, body = http.StatusBadRequest, validationBody
	} else {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			status, message = http.StatusRequestEntityTooLarge, "Request entity too large"
		}
	}
	return status, message, body, invalidStatusErr
}

// ErrorStatus returns the HTTP status code that WriteErrorResponse assigns to err.
func ErrorStatus(err error) int {
	status, _, _, _ := classifyError(err)
	return status
}

// WriteErrorResponse는 오류가 발생한 위치와 무관하게 같은 HTTP 응답 규칙을 적용합니다.
// 명시적인 HTTPError는 일반 오류 분류보다 우선하며 400~599 상태만 허용합니다.
func WriteErrorResponse(writer httpcontract.ResponseWriter, err error) error {
	status, message, body, responseErr := classifyError(err)
	if body == nil {
		body = InputErrorJSON(err, status, message)
	}
	if writeErr := writer.WriteJSON(status, body); writeErr != nil {
		responseErr = errors.Join(responseErr, fmt.Errorf("write execution error response: %w", writeErr))
	}
	return responseErr
}
