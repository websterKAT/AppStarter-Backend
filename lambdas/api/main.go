package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"appstarter/api/middleware"
)

type Response events.APIGatewayProxyResponse

var jsonHeaders = map[string]string{"Content-Type": "application/json"}

// corsHeaders are attached to every response, including errors, so browser clients from
// any origin pass the CORS check. Authorization is a non-simple header, so browsers send
// an OPTIONS preflight before every authenticated call.
var corsHeaders = map[string]string{
	"Access-Control-Allow-Origin":  "*",
	"Access-Control-Allow-Headers": "Authorization,Content-Type",
	"Access-Control-Allow-Methods": "GET,POST,PUT,PATCH,DELETE,OPTIONS",
}

var tableName string

// setup runs once per cold start. It lives here rather than in init() so tests can load
// the package without AWS credentials or a Firebase service account.
func setup() {
	ctx := context.Background()

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("unable to load AWS SDK config: %v", err)
	}
	db = dynamodb.NewFromConfig(cfg)

	tableName = os.Getenv("TABLE_NAME")
	if tableName == "" {
		log.Fatal("TABLE_NAME environment variable is not set")
	}

	if err := middleware.InitFirebaseAuth(ctx); err != nil {
		log.Fatalf("unable to initialise Firebase auth: %v", err)
	}

	// Deliberately not fatal — see initPlayClient. A deployment that never reads a
	// purchase (local testing, an app without billing yet) should not refuse to start
	// over a billing credential it does not use.
	if err := initPlayClient(ctx); err != nil {
		log.Printf("level=error msg=%q err=%q",
			"Google Play billing is not configured; subscription endpoints will fail", err.Error())
	}
}

// requestContext is the per-request data handlers actually need, extracted once by the
// router so handlers never touch the raw API Gateway event.
type requestContext struct {
	Method string
	Path   string
	UID    string
	Email  string
	Body   string
	Query  map[string]string
	Params map[string]string
}

// handlerFunc returns the success status and body; failures are returned as an error
// (ideally a *middleware.APIError) and rendered centrally by respond.
type handlerFunc func(ctx context.Context, rc requestContext) (int, interface{}, error)

// access is how much a caller must prove before a route will run. The zero value is
// accessPaid, so a route added without a considered access level sits behind the
// subscription: that mistake surfaces the first time anyone calls it, where the reverse
// would quietly give the product away.
type access int

const (
	// accessPaid needs a signed-in user with a live subscription.
	accessPaid access = iota
	// accessSignedIn needs a valid token and nothing more.
	accessSignedIn
	// accessOnboarding is open until the onboarding wizard is finished, and paid after
	// that. The user pays at the end of the wizard, so these routes have to work before
	// there is a subscription — but once the profile is complete they are ordinary
	// writes, and a lapsed user must not keep editing through them.
	accessOnboarding
	// accessPublic takes no token at all.
	accessPublic
)

type route struct {
	handler handlerFunc
	access  access
}

// routes is the whole API. Every entry must also be in docs/openapi.yaml; openapi_test.go
// fails the build when the two drift apart.
var routes = map[string]route{
	// No token: /health so a deploy can be smoke-tested, and the Play webhook, which
	// Google calls with no Firebase session to offer.
	"GET /health":         {handler: handleHealth, access: accessPublic},
	"POST /webhooks/play": {handler: handlePlayNotification, access: accessPublic},

	// Signed in, no subscription needed: the session bootstrap, the subscription
	// endpoints themselves, and account deletion — which Google Play requires to stay
	// reachable whatever the billing state.
	"GET /me":                   {handler: handleGetMe, access: accessSignedIn},
	"DELETE /me":                {handler: handleDeleteAccount, access: accessSignedIn},
	"GET /subscription":         {handler: handleGetSubscription, access: accessSignedIn},
	"POST /subscription/verify": {handler: handleVerifyPurchase, access: accessSignedIn},

	// The onboarding wizard.
	"POST /profile":    {handler: handleCreateProfile, access: accessOnboarding},
	"PUT /preferences": {handler: handleUpdatePreferences, access: accessOnboarding},

	// Behind the subscription.
	"PATCH /profile": {handler: handleUpdateProfile},

	// The sample entity; see item.go.
	"GET /items":         {handler: handleListItems},
	"POST /items":        {handler: handleCreateItem},
	"GET /items/{id}":    {handler: handleGetItem},
	"PATCH /items/{id}":  {handler: handleUpdateItem},
	"DELETE /items/{id}": {handler: handleDeleteItem},
}

// scheduledEvent is the subset of an EventBridge event needed to tell it apart from an
// API Gateway request.
type scheduledEvent struct {
	Source     string `json:"source"`
	DetailType string `json:"detail-type"`
}

// Dispatch routes the raw payload. Today only API Gateway requests do anything, but one
// binary can serve more than one trigger: point an EventBridge schedule at a second
// function running this same code (with its own role and timeout) and the branch below
// is where its job goes. Keeping it one binary means one build and one deploy.
func Dispatch(ctx context.Context, payload json.RawMessage) (interface{}, error) {
	var event scheduledEvent
	if err := json.Unmarshal(payload, &event); err == nil && event.Source == "aws.events" {
		// Replace with your scheduled job, e.g. return runNightlyJob(ctx, time.Now()).
		log.Printf("level=info msg=%q detailType=%q", "scheduled event received; no job is wired up", event.DetailType)
		return map[string]string{"status": "ignored"}, nil
	}

	var request events.APIGatewayProxyRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, fmt.Errorf("unrecognised event payload: %w", err)
	}
	return Handler(ctx, request)
}

func Handler(ctx context.Context, request events.APIGatewayProxyRequest) (Response, error) {
	start := time.Now()

	rc := requestContext{
		Method: request.HTTPMethod,
		Path:   normalizePath(request.Path),
		Body:   request.Body,
		Query:  request.QueryStringParameters,
	}

	status, body, err := dispatch(ctx, request, &rc)
	response := respond(status, body, err)
	logRequest(ctx, rc, response.StatusCode, time.Since(start), err)

	return response, nil
}

func dispatch(ctx context.Context, request events.APIGatewayProxyRequest, rc *requestContext) (int, interface{}, error) {
	// CORS preflight: no auth, no route lookup — the browser only wants the headers.
	if rc.Method == http.MethodOptions {
		return http.StatusOK, map[string]string{}, nil
	}

	matched, params, ok := matchRoute(rc.Method, rc.Path)
	if !ok {
		return 0, nil, middleware.NotFound()
	}
	rc.Params = params

	if matched.access != accessPublic {
		// Payload format 1.0 preserves header casing; 2.0 lowercases headers.
		authHeader := request.Headers["Authorization"]
		if authHeader == "" {
			authHeader = request.Headers["authorization"]
		}

		token, err := verifyToken(ctx, authHeader)
		if err != nil {
			return 0, nil, middleware.Unauthorized(err)
		}

		rc.UID = token.UID
		rc.Email = claimString(token.Claims, "email")

		if err := requireAccess(ctx, matched.access, rc.UID); err != nil {
			return 0, nil, err
		}
	}

	return matched.handler(ctx, *rc)
}

// verifyToken is indirected through a variable so router tests can sign a caller in
// without a Firebase project, the same way db is swapped for a fake.
var verifyToken = middleware.VerifyToken

// respond renders either the handler's body or its error into a JSON response.
func respond(status int, body interface{}, err error) Response {
	if err != nil {
		apiErr := middleware.AsAPIError(err)
		status = apiErr.Status
		body = map[string]string{"error": apiErr.Message}
	}

	headers := responseHeaders()

	payload, marshalErr := json.Marshal(body)
	if marshalErr != nil {
		log.Printf("level=error msg=\"failed to marshal response body\" err=%q", marshalErr.Error())
		return Response{
			StatusCode: http.StatusInternalServerError,
			Headers:    headers,
			Body:       `{"error":"internal error"}`,
		}
	}

	return Response{
		StatusCode: status,
		Headers:    headers,
		Body:       string(payload),
	}
}

// responseHeaders merges the JSON content type with CORS headers. Even error responses
// must carry them, otherwise the browser reports a CORS failure and hides the real 4xx.
func responseHeaders() map[string]string {
	headers := make(map[string]string, len(jsonHeaders)+len(corsHeaders))
	for k, v := range jsonHeaders {
		headers[k] = v
	}
	for k, v := range corsHeaders {
		headers[k] = v
	}
	return headers
}

// logRequest emits one line per request. Caller-controlled values are quoted with %q so
// a crafted path or error message can't forge extra log lines. Email is deliberately
// omitted: uid is enough to correlate and keeps PII out of CloudWatch.
func logRequest(ctx context.Context, rc requestContext, status int, duration time.Duration, err error) {
	requestID := ""
	if lc, ok := lambdacontext.FromContext(ctx); ok {
		requestID = lc.AwsRequestID
	}

	level := "info"
	detail := ""
	if err != nil {
		apiErr := middleware.AsAPIError(err)
		level = "warn"
		// 5xx means we broke, not the caller.
		if apiErr.Status >= http.StatusInternalServerError {
			level = "error"
		}
		detail = " err=" + strconv.Quote(apiErr.Error())
	}

	log.Printf("level=%s requestId=%s method=%q path=%q status=%d uid=%s durationMs=%d%s",
		level, requestID, rc.Method, rc.Path, status, rc.UID, duration.Milliseconds(), detail)
}

// handleHealth is public so deploys can be smoke-tested without a token.
func handleHealth(ctx context.Context, rc requestContext) (int, interface{}, error) {
	return http.StatusOK, map[string]string{"status": "ok"}, nil
}

// normalizePath strips any trailing slash so "/me" and "/me/" hit the same route.
func normalizePath(path string) string {
	trimmed := strings.TrimSuffix(path, "/")
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

// matchRoute resolves a request against the route table. Literal routes win outright;
// only when none matches does it try the templated ones, so "/items" can never be
// captured by "/items/{id}".
func matchRoute(method, path string) (route, map[string]string, bool) {
	if matched, ok := routes[method+" "+path]; ok {
		return matched, nil, true
	}

	segments := strings.Split(path, "/")
	for name, matched := range routes {
		templateMethod, template, ok := strings.Cut(name, " ")
		if !ok || templateMethod != method {
			continue
		}
		if params, ok := matchTemplate(template, segments); ok {
			return matched, params, true
		}
	}

	return route{}, nil, false
}

func matchTemplate(template string, segments []string) (map[string]string, bool) {
	templateSegments := strings.Split(template, "/")
	if len(templateSegments) != len(segments) {
		return nil, false
	}

	params := map[string]string{}
	for index, templateSegment := range templateSegments {
		if strings.HasPrefix(templateSegment, "{") && strings.HasSuffix(templateSegment, "}") {
			if segments[index] == "" {
				return nil, false
			}
			params[templateSegment[1:len(templateSegment)-1]] = segments[index]
			continue
		}
		if templateSegment != segments[index] {
			return nil, false
		}
	}

	return params, true
}

func claimString(claims map[string]interface{}, key string) string {
	if value, ok := claims[key].(string); ok {
		return value
	}
	return ""
}

func main() {
	setup()
	lambda.Start(Dispatch)
}
