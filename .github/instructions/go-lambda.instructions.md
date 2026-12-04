---
description: "Use when writing or editing Go Lambda handlers, middleware, or DynamoDB access code in lambdas/. Covers handler signature, access levels, errors and response conventions."
applyTo: "lambdas/**/*.go"
---

# Go Lambda conventions

- Route handlers match `func(ctx context.Context, rc requestContext) (int, interface{}, error)`.
  Register them in `routes` in [main.go](../../lambdas/api/main.go) with a deliberate
  access level; leaving it out means `accessPaid`.
- The router owns auth, CORS, response rendering and logging. Don't build
  `events.APIGatewayProxyResponse` values or verify tokens in a handler.
- Return failures with the constructors in
  [middleware/errors.go](../../lambdas/api/middleware/errors.go). Wrap internal causes in
  `middleware.Internal(fmt.Errorf("...: %w", err))`; they are logged, never returned.
- Read the caller from `rc.UID`, path parameters from `rc.Params`, query parameters from
  `rc.Query`, the body from `rc.Body`. Scope every key with `userPK(rc.UID)`.
- Bodies are rendered with `json.Marshal` by `respond`. Return a struct or a map.
- Decode requests into structs with pointer fields; trim and length-check strings by rune
  count (`utf8.RuneCountInString`).
- Use `TransactWriteItems` with a condition for writes, and `conditionFailedAt` to turn a
  failed condition into a 404 or 409.
- New DynamoDB calls go through the `dynamoAPI` interface in
  [db.go](../../lambdas/api/db.go); add the method there and to `fakeDynamo` in `db_test.go`.
- Never log raw caller input unquoted, emails, bodies or secrets.
- Don't move setup into `init()`: tests must load the package without credentials.
- Keep [docs/DATA_MODEL.md](../../docs/DATA_MODEL.md) and
  [docs/openapi.yaml](../../docs/openapi.yaml) in step with the code.
