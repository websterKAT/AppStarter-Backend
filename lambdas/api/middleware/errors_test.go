package middleware

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestConstructorStatuses(t *testing.T) {
	cases := []struct {
		err        *APIError
		wantStatus int
	}{
		{BadRequest("bad"), http.StatusBadRequest},
		{Unauthorized(errors.New("expired")), http.StatusUnauthorized},
		{NotFound(), http.StatusNotFound},
		{Conflict("exists"), http.StatusConflict},
		{Internal(errors.New("boom")), http.StatusInternalServerError},
	}

	for _, testCase := range cases {
		if testCase.err.Status != testCase.wantStatus {
			t.Errorf("%q: status = %d, want %d", testCase.err.Message, testCase.err.Status, testCase.wantStatus)
		}
		if testCase.err.Message == "" {
			t.Errorf("status %d: message must not be empty", testCase.err.Status)
		}
	}
}

// The client-facing message must stay generic even though the cause is retained.
func TestUnauthorizedAndInternalHideTheirCause(t *testing.T) {
	cause := errors.New("service account key rejected by google")

	if got := Unauthorized(cause).Message; got != "unauthorized" {
		t.Errorf("Unauthorized message = %q, want unauthorized", got)
	}
	if got := Internal(cause).Message; got != "internal error" {
		t.Errorf("Internal message = %q, want internal error", got)
	}
}

func TestErrorIncludesCauseForLogging(t *testing.T) {
	apiErr := Internal(errors.New("dynamodb timeout"))

	if !strings.Contains(apiErr.Error(), "dynamodb timeout") {
		t.Errorf("Error() = %q, want it to include the cause", apiErr.Error())
	}
	if got := BadRequest("displayName is required").Error(); got != "displayName is required" {
		t.Errorf("Error() = %q, want just the message when there is no cause", got)
	}
}

func TestUnwrapFindsTheCause(t *testing.T) {
	cause := errors.New("root cause")

	if !errors.Is(Internal(cause), cause) {
		t.Error("errors.Is should find the wrapped cause")
	}
	if errors.Unwrap(BadRequest("no cause")) != nil {
		t.Error("Unwrap should return nil when there is no cause")
	}
}

func TestAsAPIErrorPassesThrough(t *testing.T) {
	original := Conflict("profile already initialized")

	if got := AsAPIError(original); got != original {
		t.Errorf("AsAPIError returned a different error: %v", got)
	}
}

func TestAsAPIErrorUnwrapsNestedAPIError(t *testing.T) {
	wrapped := fmt.Errorf("saving profile: %w", BadRequest("displayName is required"))

	got := AsAPIError(wrapped)
	if got.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", got.Status, http.StatusBadRequest)
	}
	if got.Message != "displayName is required" {
		t.Errorf("message = %q, want displayName is required", got.Message)
	}
}

// Anything that isn't an APIError must default to a 500 with a generic message, so an
// unexpected failure can't leak detail to the client.
func TestAsAPIErrorDefaultsToInternal(t *testing.T) {
	got := AsAPIError(errors.New("table app-data not found in account 1234"))

	if got.Status != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", got.Status, http.StatusInternalServerError)
	}
	if got.Message != "internal error" {
		t.Errorf("message = %q, want internal error", got.Message)
	}
}
