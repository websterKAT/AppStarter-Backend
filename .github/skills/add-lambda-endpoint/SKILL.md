---
name: add-lambda-endpoint
description: 'Use when adding a new API endpoint/handler to lambdas/api, or changing an existing route''s access level, request or response. Covers handler wiring, access levels, the OpenAPI contract and tests.'
---

# Add an API endpoint

## Procedure

1. **Model the data first.** If the route reads or writes a new kind of item, follow the
   [dynamodb-entity](../dynamodb-entity/SKILL.md) skill before writing the handler.
2. **Choose the access level** deliberately:
   - `accessPublic`: no token. Only for things with no user (health, webhooks with their
     own secret).
   - `accessSignedIn`: any valid token. Session bootstrap, billing, account deletion.
   - `accessOnboarding`: free until onboarding is finished, paid after.
   - `accessPaid` (default): everything else.
3. **Write the handler** following
   [go-lambda.instructions.md](../../instructions/go-lambda.instructions.md). The nearest
   example is usually [item.go](../../../lambdas/api/item.go): parse into a pointer-field
   struct, validate, build keys from `userPK(rc.UID)`, write conditionally, return
   `(status, body, nil)` or a `middleware.*` error.
4. **Register it** in `routes` in [main.go](../../../lambdas/api/main.go). Path parameters
   are `{name}` segments, read from `rc.Params["name"]`.
5. **Document it** in [docs/openapi.yaml](../../../docs/openapi.yaml): path, method,
   `security: []` if public, request body, every status code it can return.
   `openapi_test.go` fails until the route and the spec match.
6. **Test it** in the handler's `_test.go` with `useFakeDB`: success, validation failures,
   not found, and the condition-failure path.
7. **IAM**: a new AWS call needs its action on the function's role in
   [terraform/main.tf](../../../terraform/main.tf).
8. **Run** `gofmt -l .`, `go vet ./...`, `go test ./...` from `lambdas/api`.
9. **Tell the user** the mobile app's `docs/api/openapi.yaml` copy needs the same change.

Don't run `terraform apply` or deploy as part of this.
