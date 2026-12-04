# Everything the API needs, and nothing it does not: one table, one function, one HTTP
# API, the role and logs that go with them, and (optionally) the role GitHub Actions
# assumes to ship new code.
#
# Terraform owns the shape of the infrastructure. It deliberately does not own two things
# that change far more often: the function's code, which .github/workflows/deploy-api.yml
# ships on every push to main, and its environment variables, which hold secrets and are
# written by scripts/set-lambda-env.ps1. See the lifecycle block on the function.

locals {
  function_name = "${var.project_name}-api"
}

# ==========================================
# DATABASE
# ==========================================

# One table for every entity. Each user's items share the partition USER#<uid>, and the
# sort key says what the item is (PROFILE, SUBSCRIPTION, ITEM#<id>...). See
# docs/DATA_MODEL.md.
resource "aws_dynamodb_table" "main" {
  name         = var.dynamodb_table_name
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "PK"
  range_key    = "SK"

  attribute {
    name = "PK"
    type = "S"
  }

  attribute {
    name = "SK"
    type = "S"
  }

  # Lets you restore the table to any second in the last 35 days: the undo for a bad
  # deploy or a mistaken bulk write. It costs a fraction of the storage price.
  point_in_time_recovery {
    enabled = true
  }

  # Items that should expire on their own carry a "ttl" epoch-seconds attribute. Nothing
  # in the boilerplate sets it yet; it is on so that adding one needs no infra change.
  ttl {
    attribute_name = "ttl"
    enabled        = true
  }

  deletion_protection_enabled = var.table_deletion_protection
}

# ==========================================
# API FUNCTION
# ==========================================

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "api" {
  name               = "${var.project_name}-api-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
}

# Write to CloudWatch Logs. The log group itself is created below, so the function never
# needs logs:CreateLogGroup in practice, but the managed policy is the conventional way
# to grant the rest.
resource "aws_iam_role_policy_attachment" "api_logs" {
  role       = aws_iam_role.api.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

# Only the calls the handlers make, on only this table.
#
# TransactWriteItems is not an IAM action of its own: DynamoDB authorises each write
# inside a transaction as the action it performs, so PutItem, UpdateItem and DeleteItem
# (and ConditionCheckItem, for a transaction that only checks a condition) are what it
# needs. BatchWriteItem, on the other hand, is checked as itself; account deletion uses
# it to clear a user's partition.
#
# There is deliberately no Scan: the API only ever reads one user's partition. A job that
# genuinely needs to read across users belongs in its own function with its own role.
data "aws_iam_policy_document" "api_dynamodb" {
  statement {
    actions = [
      "dynamodb:GetItem",
      "dynamodb:Query",
      "dynamodb:PutItem",
      "dynamodb:UpdateItem",
      "dynamodb:DeleteItem",
      "dynamodb:ConditionCheckItem",
      "dynamodb:BatchWriteItem",
    ]
    resources = [aws_dynamodb_table.main.arn]
  }
}

resource "aws_iam_role_policy" "api_dynamodb" {
  name   = "${var.project_name}-api-dynamodb"
  role   = aws_iam_role.api.id
  policy = data.aws_iam_policy_document.api_dynamodb.json
}

# Created before the function so Lambda does not create it first with no expiry: logs
# carry uids and request paths, and should not be kept forever by accident.
resource "aws_cloudwatch_log_group" "api" {
  name              = "/aws/lambda/${local.function_name}"
  retention_in_days = var.log_retention_days
}

# Lambda refuses to create a function without code, so it starts with a placeholder.
# The first run of the deploy workflow replaces it with the real binary.
data "archive_file" "placeholder" {
  type        = "zip"
  output_path = "${path.module}/.placeholder.zip"

  source {
    content  = "placeholder: deploy the real binary with .github/workflows/deploy-api.yml"
    filename = "bootstrap"
  }
}

resource "aws_lambda_function" "api" {
  function_name = local.function_name
  role          = aws_iam_role.api.arn

  # A Go binary named "bootstrap" on the OS-only runtime. arm64 is cheaper per
  # millisecond than x86_64 and Go cross-compiles to it for free; the deploy workflow
  # reads this architecture back and builds to match.
  runtime       = "provided.al2023"
  handler       = "bootstrap"
  architectures = ["arm64"]

  filename         = data.archive_file.placeholder.output_path
  source_code_hash = data.archive_file.placeholder.output_base64sha256

  memory_size = var.api_lambda_memory
  timeout     = var.api_lambda_timeout

  environment {
    variables = {
      TABLE_NAME = aws_dynamodb_table.main.name
    }
  }

  # Two things change outside Terraform, on purpose:
  #
  # - The code. CI ships a new binary on every push; without ignoring filename and
  #   source_code_hash, the next apply would put the placeholder back and take the API
  #   down.
  # - The environment. It holds the Firebase service account key and the Play webhook
  #   secret, which must not be in Terraform state. scripts/set-lambda-env.ps1 writes the
  #   whole map, TABLE_NAME included, and an apply would otherwise replace it with just
  #   TABLE_NAME above and break token verification. The cost is that TABLE_NAME is set in
  #   two places: change the table name in both.
  lifecycle {
    ignore_changes = [environment, filename, source_code_hash]
  }

  depends_on = [
    aws_cloudwatch_log_group.api,
    aws_iam_role_policy_attachment.api_logs,
  ]
}

# ==========================================
# HTTP API
# ==========================================

resource "aws_apigatewayv2_api" "http" {
  name          = "${var.project_name}-http-api"
  protocol_type = "HTTP"

  # The Lambda also answers OPTIONS and sets CORS headers on every response, so browsers
  # work either way; this makes API Gateway answer preflights without invoking it.
  cors_configuration {
    allow_origins = var.cors_allow_origins
    allow_methods = ["GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"]
    allow_headers = ["Authorization", "Content-Type"]
    max_age       = 3600
  }
}

# Payload format 1.0, not the HTTP API default of 2.0. The handler decodes
# events.APIGatewayProxyRequest and routes on its HTTPMethod and Path fields, which only
# the 1.0 format fills in; under 2.0 they arrive empty and every request is a 404.
resource "aws_apigatewayv2_integration" "api" {
  api_id                 = aws_apigatewayv2_api.http.id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_function.api.invoke_arn
  integration_method     = "POST"
  payload_format_version = "1.0"
}

# Every path goes to the one function, whose router (lambdas/api/main.go) decides what
# exists. Adding a route is then a code change only, never an infra change.
resource "aws_apigatewayv2_route" "default" {
  api_id    = aws_apigatewayv2_api.http.id
  route_key = "$default"
  target    = "integrations/${aws_apigatewayv2_integration.api.id}"
}

# The $default stage serves at the API's root URL with no /stage prefix, and auto_deploy
# publishes route changes without a separate deployment resource.
resource "aws_apigatewayv2_stage" "default" {
  api_id      = aws_apigatewayv2_api.http.id
  name        = "$default"
  auto_deploy = true

  default_route_settings {
    throttling_burst_limit = 100
    throttling_rate_limit  = 50
  }
}

resource "aws_lambda_permission" "api_gateway" {
  statement_id  = "AllowInvokeFromHttpApi"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.api.function_name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.http.execution_arn}/*/*"
}

# ==========================================
# GITHUB ACTIONS DEPLOY ROLE (optional)
# ==========================================

# GitHub Actions authenticates with a short-lived OIDC token instead of stored AWS keys.
# Skipped entirely while github_repository is empty.

locals {
  deploy_enabled = var.github_repository != ""
}

resource "aws_iam_openid_connect_provider" "github" {
  count = local.deploy_enabled && var.create_github_oidc_provider ? 1 : 0

  url            = "https://token.actions.githubusercontent.com"
  client_id_list = ["sts.amazonaws.com"]
  # AWS validates GitHub's certificate itself and ignores this value, but older
  # providers still require one to be set.
  thumbprint_list = ["6938fd4d98bab03faadb97b34396831e3780aea1"]
}

data "aws_iam_openid_connect_provider" "github" {
  count = local.deploy_enabled && !var.create_github_oidc_provider ? 1 : 0
  url   = "https://token.actions.githubusercontent.com"
}

locals {
  github_oidc_provider_arn = !local.deploy_enabled ? "" : (
    var.create_github_oidc_provider
    ? aws_iam_openid_connect_provider.github[0].arn
    : data.aws_iam_openid_connect_provider.github[0].arn
  )
}

# Only a job running in this repository's deploy environment may assume the role. The
# environment is part of the subject claim, which is why the workflow declares
# `environment: prod`: a pull request from a fork cannot run in it.
data "aws_iam_policy_document" "github_assume" {
  count = local.deploy_enabled ? 1 : 0

  statement {
    actions = ["sts:AssumeRoleWithWebIdentity"]

    principals {
      type        = "Federated"
      identifiers = [local.github_oidc_provider_arn]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:aud"
      values   = ["sts.amazonaws.com"]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:${var.github_repository}:environment:${var.github_environment}"]
    }
  }
}

resource "aws_iam_role" "github_deploy" {
  count = local.deploy_enabled ? 1 : 0

  name               = "${var.project_name}-github-deploy"
  assume_role_policy = data.aws_iam_policy_document.github_assume[0].json
}

# Replace the code and read the configuration back, on this one function. Nothing that
# could change its role, its environment or anything else in the account.
data "aws_iam_policy_document" "github_deploy" {
  count = local.deploy_enabled ? 1 : 0

  statement {
    actions = [
      "lambda:UpdateFunctionCode",
      "lambda:GetFunction",
      "lambda:GetFunctionConfiguration",
    ]
    resources = [aws_lambda_function.api.arn]
  }
}

resource "aws_iam_role_policy" "github_deploy" {
  count = local.deploy_enabled ? 1 : 0

  name   = "${var.project_name}-deploy-api-code"
  role   = aws_iam_role.github_deploy[0].id
  policy = data.aws_iam_policy_document.github_deploy[0].json
}
