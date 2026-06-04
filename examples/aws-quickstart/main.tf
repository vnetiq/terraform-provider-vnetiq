# AWS quickstart — end-to-end allocation + VPC.
#
# vnetiq_allocation carves a non-overlapping child CIDR out of the
# parent reservation, and aws_vpc consumes that CIDR. The two are
# bound by `cidr_block = vnetiq_allocation.app_vpc.cidr` so the
# allocation has to land before the VPC is created.
#
# IMPORTANT — read examples/aws-quickstart/README.md first.
# The most common failure mode at the AWS layer is `VpcLimitExceeded`
# (default soft quota is 5 VPCs per region). When that happens the
# VNet IQ allocation has already been created in your Terraform state
# but no AWS VPC exists. `terraform destroy` releases the allocation
# cleanly — do NOT delete it directly via the VNet IQ API or you'll
# desync the state file.

terraform {
  required_version = ">= 1.5"

  required_providers {
    vnetiq = {
      source  = "vnetiq/vnetiq"
      version = "~> 0.2"
    }
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

provider "vnetiq" {
  # api_url defaults to https://api.vnetiq.com.
  # api_token reads from VNETIQ_API_TOKEN env var; prefer that over
  # putting the token in HCL.
}

provider "aws" {
  region = var.aws_region
}

variable "aws_region" {
  type        = string
  description = "AWS region in which to create the new VPC. Pick a region with at least one VPC slot free under the EC2 quota (default 5/region). See examples/aws-quickstart/README.md for the pre-flight check."
  default     = "us-east-1"
}

variable "vnetiq_organization_id" {
  type        = string
  description = "VNet IQ organization UUID. From https://app.vnetiq.com/orgs/<this-uuid>/..."
}

variable "vnetiq_reservation_id" {
  type        = string
  description = "Parent reservation UUID. The allocation carves a /24 out of this block."
}

resource "vnetiq_allocation" "app_vpc" {
  organization_id = var.vnetiq_organization_id
  reservation_id  = var.vnetiq_reservation_id
  prefix_len      = 24
  label           = "aws-quickstart-vpc"
}

resource "aws_vpc" "app" {
  cidr_block = vnetiq_allocation.app_vpc.cidr

  tags = {
    Name   = "aws-quickstart-vpc"
    Source = "terraform-provider-vnetiq/examples/aws-quickstart"
  }
}

output "allocated_cidr" {
  value       = vnetiq_allocation.app_vpc.cidr
  description = "CIDR returned by the VNet IQ allocator and consumed by the AWS VPC."
}

output "vpc_id" {
  value       = aws_vpc.app.id
  description = "AWS VPC ID, available after the apply completes successfully."
}
