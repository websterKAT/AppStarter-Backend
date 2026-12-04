variable "aws_region" {
  description = "The AWS region to deploy into."
  type        = string
  default     = "us-east-1"
}

variable "project_name" {
  description = "Prefix for every resource name. Lowercase letters, digits and hyphens."
  type        = string
  default     = "appstarter"
}

variable "dynamodb_table_name" {
  description = "Name of the single DynamoDB table. Must match TABLE_NAME in scripts/set-lambda-env.ps1."
  type        = string
  default     = "appstarter_data"
}

variable "table_deletion_protection" {
  description = "Refuse to delete the table, including from `terraform destroy`. Turn off only to tear down a throwaway environment."
  type        = bool
  default     = true
}

variable "api_lambda_memory" {
  description = "Memory for the API Lambda (MB). CPU scales with it; 256 keeps cold starts short."
  type        = number
  default     = 256
}

variable "api_lambda_timeout" {
  description = "Timeout for the API Lambda (seconds). API Gateway gives up after 30 regardless."
  type        = number
  default     = 10
}

variable "log_retention_days" {
  description = "How long CloudWatch keeps the API's logs. Keep it in step with what the privacy policy promises."
  type        = number
  default     = 30
}

variable "cors_allow_origins" {
  description = "Origins allowed to call the API from a browser. The mobile app is not subject to CORS."
  type        = list(string)
  default     = ["*"]
}

variable "github_repository" {
  description = "\"owner/repo\" whose GitHub Actions may deploy the function code. Empty skips the deploy role."
  type        = string
  default     = ""
}

variable "github_environment" {
  description = "GitHub Actions environment the deploy job runs in. The OIDC trust is pinned to it."
  type        = string
  default     = "prod"
}

variable "create_github_oidc_provider" {
  description = "Create the GitHub OIDC identity provider. An AWS account holds at most one, so set false if another stack already created it."
  type        = bool
  default     = true
}

variable "common_tags" {
  description = "Tags applied to every resource."
  type        = map(string)
  default = {
    Project     = "AppStarter"
    Environment = "prod"
    ManagedBy   = "Terraform"
  }
}
