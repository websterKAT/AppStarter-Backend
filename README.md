# AppStarter (backend)

A Go backend boilerplate for subscription apps: one Lambda behind an API Gateway HTTP API,
one DynamoDB table, Firebase for sign-in, Google Play for billing, Terraform for the
infrastructure and GitHub Actions for deploys. Copy it, rename it, `terraform apply`, and
add your own endpoints.

Its client is the sibling repository
[AppStarter-Mobile](https://github.com/websterKAT/AppStarter-Mobile) (Flutter). The contract between
them is [docs/openapi.yaml](docs/openapi.yaml); the app keeps a copy.

Both were extracted from a production app, so the patterns here have shipped to Google
Play.

- API reference: [docs/openapi.yaml](docs/openapi.yaml)
- Data model: [docs/DATA_MODEL.md](docs/DATA_MODEL.md)

## What's included

| Area | What you get |
|---|---|
| Router | A route table where every route declares its **access level**: public, signed in, onboarding (free until onboarding is finished), or paid (the default, so a forgotten level fails closed). Path parameters, CORS, one structured log line per request with no PII ([main.go](lambdas/api/main.go)). |
| Auth | Firebase ID token verification ([middleware/auth.go](lambdas/api/middleware/auth.go)). The verified uid scopes every key. |
| Errors | `middleware.BadRequest/NotFound/Conflict/...`. A 500's cause is logged and never returned ([middleware/errors.go](lambdas/api/middleware/errors.go)). |
| Account | `GET /me` session bootstrap, a two-step resumable onboarding flow, and `DELETE /me` (data first, then the Firebase identity, safe to repeat) ([profile.go](lambdas/api/profile.go)). |
| Billing | Google Play subscriptions: server-side purchase verification bound to the buyer's uid, acknowledgement (Play refunds unacknowledged purchases after 3 days), Real-time Developer Notifications webhook, free complimentary grants, and the 402 gate on paid routes ([subscription.go](lambdas/api/subscription.go)). |
| Sample entity | `/items`: CRUD with paging cursors, soft deletes and optimistic concurrency, written to be copied ([item.go](lambdas/api/item.go)). |
| Tests | Fakes for DynamoDB, Firebase and Play, so `go test ./...` needs no credentials. [openapi_test.go](lambdas/api/openapi_test.go) fails the build when the router and the spec drift apart. |
| Infrastructure | [terraform/](terraform): table (PITR, deletion protection), function (arm64), log group with retention, HTTP API, and an optional least-privilege GitHub OIDC deploy role. |
| CI/CD | [ci.yml](.github/workflows/ci.yml) (gofmt, tidy, vet, race tests, cross-compile, terraform fmt/validate) and [deploy-api.yml](.github/workflows/deploy-api.yml) (test, build for the function's architecture, deploy, health check). |
| Scripts | [scripts/rename.ps1](scripts/rename.ps1) makes the boilerplate yours; [scripts/set-lambda-env.ps1](scripts/set-lambda-env.ps1) pushes secrets to the function. |

Everything stays inside the AWS free tier at low volume: Lambda, HTTP API and on-demand
DynamoDB, with nothing always-on.

## Layout

| Path | What it is |
|---|---|
| `lambdas/api/` | The whole API, one Go module and one binary. `Dispatch` also recognises an EventBridge schedule, for when you add a scheduled job. |
| `lambdas/api/middleware/` | Token verification and error types. |
| `terraform/` | The infrastructure. Owns everything except the function's code (CI ships it) and its environment variables (the script sets them). |
| `scripts/` | `rename.ps1`, `set-lambda-env.ps1`. |
| `docs/` | `openapi.yaml` (the contract), `DATA_MODEL.md` (the table). |

## Quick start

Prerequisites: Go (version in `lambdas/api/go.mod`), Terraform ≥ 1.6, the AWS CLI signed in
to your account, a Firebase project, and PowerShell for the scripts (built into Windows;
install PowerShell 7 and run them with `pwsh` on macOS and Linux).

### 1. Rename

```powershell
git clone https://github.com/websterKAT/AppStarter-Backend.git MyApp-Backend
cd MyApp-Backend
git remote remove origin
.\scripts\rename.ps1 -Name "MyApp" -PackageId "com.mycompany.myapp"
cd lambdas/api; go mod tidy; go test ./...; cd ../..
git commit -am "Rename to MyApp"
```

Use the same `-Name` and `-PackageId` as for the mobile repo. The Go module becomes
`myapp/api`, resources are prefixed `myapp-`, and the table is `myapp_data`.

### 2. Create the infrastructure

```powershell
cd terraform
terraform init
terraform apply -var 'github_repository=<owner>/<repo>'
```

Leave out `github_repository` to skip the GitHub deploy role. If your AWS account already
has the GitHub OIDC provider (from another project), add
`-var 'create_github_oidc_provider=false'`. Note the outputs:

| Output | Goes to |
|---|---|
| `api_url` | The app's `kApiBaseUrl`, and the GitHub variable `API_BASE_URL` |
| `function_name` | GitHub variable `LAMBDA_FUNCTION_NAME` (and `set-lambda-env.ps1`, already right after the rename) |
| `deploy_role_arn` | GitHub variable `AWS_DEPLOY_ROLE_ARN` |
| `table_name` | Already right in `set-lambda-env.ps1` after the rename |

State is local (`terraform/terraform.tfstate`, gitignored). Before anyone else or CI runs
Terraform, move it to S3: the commented `backend "s3"` block in
[versions.tf](terraform/versions.tf) says how.

### 3. Give the function its secrets

1. Firebase console → *Project settings → Service accounts → Generate new private key*.
   Save it in the repo root; its name must match `*firebase-adminsdk*.json` (gitignored).
2. Generate the Play webhook secret into `play-rtdn-secret.txt` (gitignored):

   ```powershell
   [Convert]::ToBase64String((1..32 | ForEach-Object { Get-Random -Max 256 })).Replace('+','-').Replace('/','_').TrimEnd('=') | Set-Content play-rtdn-secret.txt -NoNewline
   ```

3. `.\scripts\set-lambda-env.ps1`

### 4. Deploy the code

In GitHub: create an environment named **prod**, then add these as **Variables** (not
Secrets: the `vars` context cannot read secrets, and none of them are sensitive) under
*Settings → Secrets and variables → Actions*:

| Variable | Value |
|---|---|
| `AWS_DEPLOY_ROLE_ARN` | `deploy_role_arn` output |
| `AWS_REGION` | e.g. `us-east-1` |
| `LAMBDA_FUNCTION_NAME` | `function_name` output |
| `API_BASE_URL` | `api_url` output (optional; enables the post-deploy health check) |

Push to `main` (or run **Deploy API** by hand). Until the first deploy the function holds
a placeholder and every request fails.

### 5. Smoke-test

```powershell
curl https://<api-id>.execute-api.<region>.amazonaws.com/health     # {"status":"ok"}
```

Then sign in from the app; `GET /me` succeeding means token verification works. A bad
service account key only shows up on the first cold start, not at deploy time.

## Local development

```bash
cd lambdas/api
go test ./...
go vet ./...
```

Tests need no AWS credentials, Firebase key or Play access: `setup()` lives outside
`init()` so the package loads without them, DynamoDB is faked through the `dynamoAPI`
interface, and Firebase and Play sit behind variables the tests swap out.

## Adding an endpoint or an entity

[item.go](lambdas/api/item.go) is the worked example, and its header comment is the
checklist. In short:

1. **Model the data** in [docs/DATA_MODEL.md](docs/DATA_MODEL.md): `PK = USER#<uid>`, a new
   SK prefix, the audit fields.
2. **Write the handler** with the `handlerFunc` signature, returning `(status, body, err)`.
   Return failures as `middleware.*` errors, and wrap internal causes in
   `middleware.Internal(fmt.Errorf("...: %w", err))`.
3. **Register the route** in `routes` in [main.go](lambdas/api/main.go). Routes are paid
   unless you give them another access level, and that is deliberate.
4. **Document it** in [docs/openapi.yaml](docs/openapi.yaml); `openapi_test.go` fails until
   you do. Copy the file to the app's `docs/api/openapi.yaml`.
5. **Test it** next to the handler, with `useFakeDB`.

New AWS calls need an IAM action on the function's role in
[terraform/main.tf](terraform/main.tf); the policy grants only what the handlers use.

## Secrets

The only secrets are the **Firebase service account JSON** (verifies ID tokens, deletes
users, and doubles as the Play API credential) and the **Play webhook secret**. Both live
only in the function's environment, set by [set-lambda-env.ps1](scripts/set-lambda-env.ps1).
They are not in Terraform state and not in GitHub: the deploy workflow only replaces code
and authenticates with OIDC, so it needs neither.

- `aws lambda update-function-configuration --environment` **replaces the whole map**.
  Every variable goes through the script, which always writes the complete set; add new
  ones to `$variables` there.
- Lambda caps all environment variables at **4 KB combined**, and a service account key is
  most of 2 KB. The script compacts the JSON and refuses a payload over the limit.
- The script writes its payload to the system temp folder and deletes it afterwards.
  Never write it into the repo.
- Never print a value; list names with
  `aws lambda get-function-configuration --function-name <fn> --query 'Environment.Variables.keys(@)'`.
- **Rotating the Firebase key**: create the new key, run the script, verify, and only then
  delete the old key.

| Variable | Required | Purpose |
|---|---|---|
| `TABLE_NAME` | yes | The DynamoDB table |
| `FIREBASE_SERVICE_ACCOUNT_JSON` | yes | Token verification, user deletion, and the Play API credential |
| `PLAY_PACKAGE_NAME` | for billing | The Android application id |
| `PLAY_RTDN_SECRET` | for billing | Shared secret on the webhook URL |
| `PLAY_SERVICE_ACCOUNT_JSON` | no | A separate Play credential. Usually leave unset: two keys do not fit in 4 KB. |

## Google Play billing

The app sells one subscription product with `monthly` and `annual` base plans, each with a
free-trial offer. Google Play takes the payment, times the trial and decides entitlement;
this service verifies what Play says and caches it on the `SUBSCRIPTION` item, and every
paid route checks it.

| Method | Path | Called by |
|---|---|---|
| GET | `/subscription` | The app's Settings screen |
| POST | `/subscription/verify` | The app, after Play reports a purchase |
| POST | `/webhooks/play` | Google Pub/Sub, on every lifecycle event |

Two rules hold it together:

- **The purchase carries the buyer's uid.** The app sets the Firebase uid as Play's
  obfuscated account id; verify refuses a purchase whose id is another user's (403), and
  the webhook uses it to find the user, since Play's notifications carry no identity.
- **Acknowledge within three days, or Play refunds.** Verify acknowledges before it writes
  the entitlement, and a failure is logged rather than returned; the app re-verifies on
  every launch. If `could not acknowledge Play purchase` appears in CloudWatch, treat it
  as urgent: it is revenue silently reversing.

### Play Console setup

1. Upload a build signed with your upload key to a testing track (Play needs one before it
   offers billing).
2. **Monetize → Products → Subscriptions** → create `<slug>_pro` with base plans `monthly`
   (P1M) and `annual` (P1Y), auto-renewing, plus a free-trial offer on each. Activate the
   plans **and** the offers.

   The trial is detected by an offer being present on the purchase (see
   `fromSubscriptionPurchaseV2`). If you add a non-trial offer (a discount, a win-back),
   match the trial offer by id instead.
3. Set a grace period and enable account hold.
4. **Users and permissions** → invite the Firebase service account's email
   (`firebase-adminsdk-…@<project>.iam.gserviceaccount.com`) with permission to view
   financial data and manage orders and subscriptions. `initPlayClient` uses the Firebase
   credential when `PLAY_SERVICE_ACCOUNT_JSON` is unset.
5. Enable the **Google Play Android Developer API** in that Google Cloud project.
6. **License testing** → add your testers. Their subscriptions renew every few minutes.

### Real-time Developer Notifications

1. In Google Cloud, create a Pub/Sub topic and grant
   `google-play-developer-notifications@system.gserviceaccount.com` the **Pub/Sub
   Publisher** role on it.
2. Create a **push** subscription on the topic with the endpoint
   `<api_url>/webhooks/play?token=<contents of play-rtdn-secret.txt>`.
3. Play Console → **Monetization setup** → set the topic, and send a test notification.
   The function logs `received Play test notification`.

Pub/Sub retries any non-2xx with backoff for days, so the handler answers 200 to anything a
retry could not fix and logs it; only a failure a retry could fix returns 5xx.

### Giving someone the app free

Put a `COMPLIMENTARY` item in their partition: it unlocks every paid route, Play never
overwrites it, and it needs no deploy. Find their uid (Firebase console → Authentication),
then:

```sh
NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)
aws dynamodb put-item --table-name appstarter_data --condition-expression "attribute_not_exists(PK)" --item '{
  "PK": {"S": "USER#<uid>"}, "SK": {"S": "COMPLIMENTARY"}, "entityType": {"S": "complimentary"},
  "email": {"S": "someone@example.com"}, "note": {"S": "Beta tester"},
  "createdAt": {"S": "'$NOW'"}, "updatedAt": {"S": "'$NOW'"},
  "isActive": {"BOOL": true}, "version": {"N": "1"}}'
```

Delete the item to revoke it. Don't hand-write a `SUBSCRIPTION` row instead: the next Play
notification overwrites it.

### No subscription in your app?

Change the paid routes in `main.go` to `accessSignedIn`. `GET /me` still reports
`hasAccess: false`, so also return `"hasAccess": true` from `subscriptionView`, or remove
the `subscription` field (the app treats a missing field as "billing not enforced").

## Deployment

Pushing to `main` with changes under `lambdas/api/**` runs
[deploy-api.yml](.github/workflows/deploy-api.yml): tests, OIDC into the deploy role (which
may only update this one function's code), a build matching the function's architecture,
the code update, and a `/health` check.

| Change | How it ships |
|---|---|
| Code | Push to `main` |
| Infrastructure | `terraform apply` |
| Environment variables, secrets | `scripts/set-lambda-env.ps1` |

Logs are in CloudWatch under `/aws/lambda/<function>`, kept for `log_retention_days`
(30 by default). Each request logs method, path, status, uid and duration, but no email
and no bodies.

## License

[MIT](LICENSE). Use it for any app, commercial or not; keep the licence notice in copies
of this code.
