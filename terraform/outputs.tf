output "api_url" {
  description = "Base URL of the API. Put it in the app's API_BASE_URL and in the GitHub variable API_BASE_URL."
  # api_endpoint rather than the stage's invoke_url, which ends in "/": the app appends
  # paths that start with "/", and "//me" matches no route.
  value = aws_apigatewayv2_api.http.api_endpoint
}

output "table_name" {
  description = "The DynamoDB table. Must match TABLE_NAME in scripts/set-lambda-env.ps1."
  value       = aws_dynamodb_table.main.name
}

output "function_name" {
  description = "The API Lambda. Set it as the GitHub variable LAMBDA_FUNCTION_NAME and in scripts/set-lambda-env.ps1."
  value       = aws_lambda_function.api.function_name
}

output "deploy_role_arn" {
  description = "Role GitHub Actions assumes to deploy. Set it as the GitHub variable AWS_DEPLOY_ROLE_ARN. Empty when github_repository is unset."
  value       = local.deploy_enabled ? aws_iam_role.github_deploy[0].arn : ""
}
