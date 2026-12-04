terraform {
  required_version = ">= 1.6"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.70"
    }
    archive = {
      source  = "hashicorp/archive"
      version = "~> 2.6"
    }
  }

  # State is local by default, which is fine for one person and one environment. Before a
  # second person (or CI) runs Terraform, move it to S3 so there is one copy of the truth:
  # create the bucket by hand once, uncomment this, and run `terraform init -migrate-state`.
  #
  # backend "s3" {
  #   bucket       = "appstarter-terraform-state"
  #   key          = "prod/terraform.tfstate"
  #   region       = "us-east-1"
  #   use_lockfile = true
  #   encrypt      = true
  # }
}

provider "aws" {
  region = var.aws_region

  default_tags {
    tags = var.common_tags
  }
}
