package middleware

import (
	"errors"
	"fmt"
	"net/http"
)

// APIError carries the HTTP status and the client-safe message for a failed request.
// Err holds the internal cause: it is logged but never returned to the client.
type APIError struct {
	Status  int
	Message string
	Err     error
}

func (e *APIError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	return e.Message
}

func (e *APIError) Unwrap() error { return e.Err }

func BadRequest(message string) *APIError {
	return &APIError{Status: http.StatusBadRequest, Message: message}
}

func Unauthorized(err error) *APIError {
	return &APIError{Status: http.StatusUnauthorized, Message: "unauthorized", Err: err}
}

func NotFound() *APIError {
	return &APIError{Status: http.StatusNotFound, Message: "not found"}
}

func Forbidden(message string) *APIError {
	return &APIError{Status: http.StatusForbidden, Message: message}
}

// PaymentRequired rejects a request from a user whose subscription is not live. It is
// kept distinct from Forbidden so the client can tell "you need to subscribe", which it
// answers by showing the paywall, from "you may not do this", which it cannot fix.
func PaymentRequired(message string) *APIError {
	return &APIError{Status: http.StatusPaymentRequired, Message: message}
}

func NotFoundMessage(message string) *APIError {
	return &APIError{Status: http.StatusNotFound, Message: message}
}

func Conflict(message string) *APIError {
	return &APIError{Status: http.StatusConflict, Message: message}
}

// TooManyRequests is a usage limit the caller has reached, such as a daily
// quota. The message says when it lifts, because retrying sooner cannot help.
func TooManyRequests(message string) *APIError {
	return &APIError{Status: http.StatusTooManyRequests, Message: message}
}

// ServiceUnavailable is a feature this deployment is not configured for.
func ServiceUnavailable(message string) *APIError {
	return &APIError{Status: http.StatusServiceUnavailable, Message: message}
}

func Internal(err error) *APIError {
	return &APIError{Status: http.StatusInternalServerError, Message: "internal error", Err: err}
}

// AsAPIError maps any error onto an APIError. Errors that aren't already an APIError
// become a 500, so an unexpected failure can never leak its detail to the client.
func AsAPIError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return Internal(err)
}
