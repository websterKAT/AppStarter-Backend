package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"appstarter/api/middleware"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

// signIn makes every token verify as uid-1 for the duration of a test, so the router
// can be exercised past the auth check without a Firebase project.
func signIn(t *testing.T) {
	t.Helper()

	original := verifyToken
	verifyToken = func(ctx context.Context, header string) (*auth.Token, error) {
		if header != "Bearer good-token" {
			return nil, errors.New("bad token")
		}
		return &auth.Token{UID: "uid-1", Claims: map[string]interface{}{"email": "user@example.com"}}, nil
	}
	t.Cleanup(func() { verifyToken = original })
}

func authed(method, path string) events.APIGatewayProxyRequest {
	return events.APIGatewayProxyRequest{
		HTTPMethod: method,
		Path:       path,
		Headers:    map[string]string{"Authorization": "Bearer good-token"},
	}
}

func TestNormalizePath(t *testing.T) {
	cases := map[string]string{
		"/me":          "/me",
		"/me/":         "/me",
		"/":            "/",
		"":             "/",
		"/profile/":    "/profile",
		"/a/b/":        "/a/b",
		"/Me":          "/Me",
		"/health/////": "/health////",
	}

	for input, want := range cases {
		if got := normalizePath(input); got != want {
			t.Errorf("normalizePath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestClaimString(t *testing.T) {
	claims := map[string]interface{}{
		"email":          "user@example.com",
		"email_verified": true,
	}

	if got := claimString(claims, "email"); got != "user@example.com" {
		t.Errorf("claimString(email) = %q, want user@example.com", got)
	}
	if got := claimString(claims, "missing"); got != "" {
		t.Errorf("claimString(missing) = %q, want empty string", got)
	}
	if got := claimString(claims, "email_verified"); got != "" {
		t.Errorf("claimString on non-string claim = %q, want empty string", got)
	}
	if got := claimString(nil, "email"); got != "" {
		t.Errorf("claimString(nil claims) = %q, want empty string", got)
	}
}

func TestRespondSuccess(t *testing.T) {
	response := respond(http.StatusCreated, map[string]string{"hello": "world"}, nil)

	if response.StatusCode != http.StatusCreated {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusCreated)
	}
	if got := response.Headers["Content-Type"]; got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if response.Body != `{"hello":"world"}` {
		t.Errorf("body = %q", response.Body)
	}
}

func TestRespondAPIErrorUsesItsStatusAndMessage(t *testing.T) {
	response := respond(http.StatusOK, nil, middleware.Conflict("profile already initialized"))

	if response.StatusCode != http.StatusConflict {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusConflict)
	}
	if response.Body != `{"error":"profile already initialized"}` {
		t.Errorf("body = %q", response.Body)
	}
}

// The internal cause of a 500 must never reach the client.
func TestRespondDoesNotLeakInternalDetail(t *testing.T) {
	secret := "dial tcp 10.0.0.5:8000: connection refused"
	response := respond(http.StatusOK, nil, middleware.Internal(errors.New(secret)))

	if response.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusInternalServerError)
	}
	if response.Body != `{"error":"internal error"}` {
		t.Errorf("body = %q, want a generic message", response.Body)
	}
}

func TestRespondUnknownErrorBecomes500(t *testing.T) {
	response := respond(http.StatusOK, nil, errors.New("some unwrapped failure"))

	if response.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusInternalServerError)
	}
	if response.Body != `{"error":"internal error"}` {
		t.Errorf("body = %q, want a generic message", response.Body)
	}
}

func TestRespondUnmarshalableBody(t *testing.T) {
	response := respond(http.StatusOK, make(chan int), nil)

	if response.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusInternalServerError)
	}
	if response.Body != `{"error":"internal error"}` {
		t.Errorf("body = %q", response.Body)
	}
}

// Browsers hide the real status when CORS headers are missing, so even error responses
// must carry them.
func TestRespondAlwaysIncludesCORSHeaders(t *testing.T) {
	responses := []Response{
		respond(http.StatusOK, map[string]string{"hello": "world"}, nil),
		respond(http.StatusOK, nil, middleware.NotFound()),
		respond(http.StatusOK, make(chan int), nil),
	}

	for _, response := range responses {
		if got := response.Headers["Access-Control-Allow-Origin"]; got != "*" {
			t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
		}
		if got := response.Headers["Access-Control-Allow-Headers"]; got == "" {
			t.Error("Access-Control-Allow-Headers is missing")
		}
		if got := response.Headers["Access-Control-Allow-Methods"]; got == "" {
			t.Error("Access-Control-Allow-Methods is missing")
		}
	}
}

// The preflight must succeed without auth, otherwise browsers never send the real request.
func TestHandlerOptionsPreflight(t *testing.T) {
	response, err := Handler(context.Background(), events.APIGatewayProxyRequest{
		HTTPMethod: http.MethodOptions,
		Path:       "/items",
	})

	if err != nil {
		t.Fatalf("Handler returned err = %v, want nil", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if got := response.Headers["Access-Control-Allow-Origin"]; got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
}

func TestHandlerUnknownRouteReturns404(t *testing.T) {
	response, _ := Handler(context.Background(), events.APIGatewayProxyRequest{
		HTTPMethod: http.MethodGet,
		Path:       "/does-not-exist",
	})

	if response.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusNotFound)
	}
}

// Route lookup happens before auth, so a known path with the wrong method is a 404
// rather than a 401.
func TestHandlerWrongMethodReturns404(t *testing.T) {
	response, _ := Handler(context.Background(), events.APIGatewayProxyRequest{
		HTTPMethod: http.MethodPost,
		Path:       "/me",
	})

	if response.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusNotFound)
	}
}

func TestHandlerPublicRouteSkipsAuth(t *testing.T) {
	response, err := Handler(context.Background(), events.APIGatewayProxyRequest{
		HTTPMethod: http.MethodGet,
		Path:       "/health",
	})

	if err != nil {
		t.Fatalf("Handler returned err = %v, want nil", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}

	var body map[string]string
	if err := json.Unmarshal([]byte(response.Body), &body); err != nil {
		t.Fatalf("body is not valid JSON: %v", err)
	}
	if body["status"] != "ok" {
		t.Errorf("body = %q", response.Body)
	}
}

// Every non-public route must reject a missing or malformed Authorization header
// before any handler runs.
func TestHandlerProtectedRoutesRequireAuth(t *testing.T) {
	signIn(t)

	protected := []events.APIGatewayProxyRequest{
		{HTTPMethod: http.MethodGet, Path: "/me"},
		{HTTPMethod: http.MethodGet, Path: "/me", Headers: map[string]string{"Authorization": "not-a-bearer-token"}},
		{HTTPMethod: http.MethodGet, Path: "/me", Headers: map[string]string{"authorization": "Bearer "}},
		{HTTPMethod: http.MethodPost, Path: "/profile", Body: `{"displayName":"Ada"}`},
		{HTTPMethod: http.MethodGet, Path: "/items"},
	}

	for _, request := range protected {
		response, err := Handler(context.Background(), request)
		if err != nil {
			t.Fatalf("Handler returned err = %v, want nil", err)
		}
		if response.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s: status = %d, want %d", request.HTTPMethod, request.Path, response.StatusCode, http.StatusUnauthorized)
		}
		if response.Body != `{"error":"unauthorized"}` {
			t.Errorf("%s %s: body = %q", request.HTTPMethod, request.Path, response.Body)
		}
	}
}

// The gate end to end: a signed-in caller with no subscription reaches the signed-in
// routes but gets a 402 from a paid one, which is what the app turns into the paywall.
func TestHandlerGatesPaidRoutesOnTheSubscription(t *testing.T) {
	signIn(t)
	useFakeDB(t, &fakeDynamo{})

	response, _ := Handler(context.Background(), authed(http.MethodGet, "/me"))
	if response.StatusCode != http.StatusOK {
		t.Errorf("GET /me: status = %d, want %d", response.StatusCode, http.StatusOK)
	}

	response, _ = Handler(context.Background(), authed(http.MethodGet, "/items"))
	if response.StatusCode != http.StatusPaymentRequired {
		t.Errorf("GET /items: status = %d, want %d", response.StatusCode, http.StatusPaymentRequired)
	}
}

func TestHandlerLetsASubscriberThrough(t *testing.T) {
	signIn(t)
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	useFakeDB(t, &fakeDynamo{
		getItemFunc: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if input.Key["SK"].(*types.AttributeValueMemberS).Value != subscriptionSK {
				return &dynamodb.GetItemOutput{}, nil
			}
			return &dynamodb.GetItemOutput{Item: mustMarshal(t, Subscription{
				IsActive: true, Status: subStateActive, CurrentPeriodEnd: future,
			})}, nil
		},
	})

	response, _ := Handler(context.Background(), authed(http.MethodGet, "/items"))
	if response.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d (body %s)", response.StatusCode, http.StatusOK, response.Body)
	}
}

// The uid handlers see is the verified one, never anything the caller sent.
func TestHandlerPassesTheVerifiedIdentity(t *testing.T) {
	signIn(t)
	useFakeDB(t, &fakeDynamo{})

	response, _ := Handler(context.Background(), authed(http.MethodGet, "/me"))

	var body map[string]interface{}
	if err := json.Unmarshal([]byte(response.Body), &body); err != nil {
		t.Fatalf("body is not valid JSON: %v", err)
	}
	if body["uid"] != "uid-1" || body["email"] != "user@example.com" {
		t.Errorf("uid = %v, email = %v", body["uid"], body["email"])
	}
}

func TestDispatchIgnoresScheduledEvents(t *testing.T) {
	result, err := Dispatch(context.Background(), json.RawMessage(
		`{"source":"aws.events","detail-type":"Scheduled Event"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.(map[string]string)["status"] != "ignored" {
		t.Errorf("result = %v", result)
	}
}

func TestDispatchRoutesAPIGatewayRequests(t *testing.T) {
	result, err := Dispatch(context.Background(), json.RawMessage(
		`{"httpMethod":"GET","path":"/health"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := result.(Response).StatusCode; got != http.StatusOK {
		t.Errorf("status = %d, want %d", got, http.StatusOK)
	}
}

// Guards against a new route being added without deciding whether it is public.
func TestOnlyExpectedRoutesArePublic(t *testing.T) {
	allowed := map[string]bool{
		"GET /health":         true,
		"POST /webhooks/play": true,
	}

	for name, matched := range routes {
		if matched.access == accessPublic && !allowed[name] {
			t.Errorf("route %q is public; unauthenticated routes need explicit review", name)
		}
	}
}

// The opposite guard, and the one that protects the revenue: a route that serves the
// user's data must not be reachable without a live subscription. Listing the unpaid
// routes by name means adding a route to the paid set is silent, while moving one out
// of it has to be done here, in the open.
func TestOnlyExpectedRoutesSkipTheSubscription(t *testing.T) {
	unpaid := map[string]access{
		"GET /health":               accessPublic,
		"POST /webhooks/play":       accessPublic,
		"GET /me":                   accessSignedIn,
		"DELETE /me":                accessSignedIn,
		"GET /subscription":         accessSignedIn,
		"POST /subscription/verify": accessSignedIn,
		"POST /profile":             accessOnboarding,
		"PUT /preferences":          accessOnboarding,
	}

	for name, matched := range routes {
		if matched.access == accessPaid {
			continue
		}
		want, listed := unpaid[name]
		if !listed {
			t.Errorf("route %q is reachable without a subscription and is not on the list", name)
			continue
		}
		if matched.access != want {
			t.Errorf("route %q has access %d, want %d", name, matched.access, want)
		}
	}
}

func TestMatchRoute(t *testing.T) {
	cases := map[string]struct {
		method     string
		path       string
		wantMatch  bool
		wantParams map[string]string
	}{
		"literal":            {http.MethodGet, "/items", true, nil},
		"templated":          {http.MethodPatch, "/items/item-1", true, map[string]string{"id": "item-1"}},
		"get templated":      {http.MethodGet, "/items/item-1", true, map[string]string{"id": "item-1"}},
		"delete templated":   {http.MethodDelete, "/items/item-1", true, map[string]string{"id": "item-1"}},
		"wrong method":       {http.MethodPut, "/items/item-1", false, nil},
		"too many segments":  {http.MethodPatch, "/items/item-1/extra", false, nil},
		"empty id":           {http.MethodPatch, "/items/", false, nil},
		"unknown collection": {http.MethodPatch, "/widgets/w-1", false, nil},
		"patch profile":      {http.MethodPatch, "/profile", true, nil},
		// Same segment count as "/items/{id}", so it must not be captured as an id.
		"nested literal": {http.MethodPost, "/subscription/verify", true, nil},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, params, ok := matchRoute(testCase.method, testCase.path)
			if ok != testCase.wantMatch {
				t.Fatalf("matched = %v, want %v", ok, testCase.wantMatch)
			}
			for key, want := range testCase.wantParams {
				if params[key] != want {
					t.Errorf("params[%q] = %q, want %q", key, params[key], want)
				}
			}
		})
	}
}

// "/items/" normalises to the collection route, not to a templated match with an empty
// id.
func TestMatchRouteFavoursLiteralRoutes(t *testing.T) {
	matched, params, ok := matchRoute(http.MethodGet, normalizePath("/items/"))
	if !ok {
		t.Fatal("GET /items/ did not match")
	}
	if len(params) != 0 {
		t.Errorf("params = %v, want none", params)
	}
	if matched.handler == nil {
		t.Error("matched route has no handler")
	}
}
