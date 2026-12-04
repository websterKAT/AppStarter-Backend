# AppStarter Backend: Agent Guidelines

This repo is the backend of an app built on the AppStarter boilerplate: a Go Lambda behind
an API Gateway HTTP API, DynamoDB (single table) for storage, Firebase for authentication,
Google Play for billing. The Flutter client lives in a separate repo (`../AppStarter-Mobile`).

## Architecture

- **Compute**: one Go module and one binary, [lambdas/api](../lambdas/api), built as a
  `bootstrap` for `provided.al2023` on arm64. `Dispatch` in `main.go` accepts API Gateway
  requests (payload format 1.0) and has a branch ready for an EventBridge schedule.
- **Routing**: the `routes` map in [main.go](../lambdas/api/main.go). Each route has an
  access level: `accessPublic`, `accessSignedIn`, `accessOnboarding` or `accessPaid` (the
  zero value, so an unconsidered route fails closed behind the subscription).
- **Auth**: the router verifies the Firebase ID token (`Authorization: Bearer <token>`) and
  puts the uid in `rc.UID`. Handlers never parse tokens.
- **Storage**: one DynamoDB table, `PK = USER#<uid>`, SK per entity. Schema and access
  patterns: [docs/DATA_MODEL.md](../docs/DATA_MODEL.md).
- **Billing**: [subscription.go](../lambdas/api/subscription.go). Entitlement is decided
  here and only here (`requireSubscription`, `subscriptionView`); clients render it.
- **Contract**: [docs/openapi.yaml](../docs/openapi.yaml). `openapi_test.go` fails when the
  router and the spec disagree.
- **Infrastructure**: [terraform/](../terraform). It owns everything except the function's
  code (CI) and environment variables (`scripts/set-lambda-env.ps1`).

## Build and test

From `lambdas/api`:

```powershell
gofmt -l .
go vet ./...
go test ./...
```

CI also runs `go mod tidy` (and fails on a diff), the race detector, an arm64 cross-compile,
and `terraform fmt -check` / `validate`.

## Conventions

- Handlers have the signature `func(ctx context.Context, rc requestContext) (int, interface{}, error)`
  and return a status and a body; `respond` marshals it with `json.Marshal`. Never build
  JSON by hand or an `events.APIGatewayProxyResponse` in a handler.
- Failures are `middleware.*` errors (`BadRequest`, `NotFoundMessage`, `Conflict`,
  `PaymentRequired`, ...). Wrap internal causes as
  `middleware.Internal(fmt.Errorf("doing x: %w", err))`: the cause is logged, never returned.
- Every key is built from `rc.UID` with `userPK`. Nothing a client sends may choose a PK.
- Every item carries `entityType`, `createdAt`, `updatedAt`, `isActive`, `version`.
  Attribute names are camelCase. Deletes are soft except account deletion.
- Writes are conditional (existence, `isActive`, `version`); map a failed condition with
  `conditionFailedAt` to a 404 or 409, never a 500.
- Request structs use pointer fields so "missing" differs from "zero".
- Logs: one line per request from the router. Never log emails, request bodies or secrets;
  quote caller-controlled values with `%q`.
- External services (DynamoDB, Firebase, Play) sit behind interfaces or variables so tests
  can swap them. Keep it that way for anything new.
- Any new AWS API call needs its IAM action added to the function's role in
  `terraform/main.tf`, scoped to the resource.
- Every route change updates `docs/openapi.yaml`; every new entity or SK prefix updates
  `docs/DATA_MODEL.md`.
- Stay serverless and pay-per-use (Lambda, HTTP API, on-demand DynamoDB). Ask before
  adding anything always-on (RDS, ElastiCache, NAT gateways).
- Pushing to `main` deploys. Never run `terraform apply`, the AWS CLI against the live
  account, or `set-lambda-env.ps1` unless the user asks.

## Skills

- [add-lambda-endpoint](skills/add-lambda-endpoint/SKILL.md): adding a route.
- [dynamodb-entity](skills/dynamodb-entity/SKILL.md): adding an entity or access pattern.
