terraform {
  required_providers {
    vnetiq = {
      source = "sivakumar-stark/vnetiq"
    }
  }
}

provider "vnetiq" {
  # api_url and api_token can also be set via VNETIQ_API_URL / VNETIQ_API_TOKEN env vars.
  # api_token is sensitive — prefer the env var or a secret manager in real deployments.
}
