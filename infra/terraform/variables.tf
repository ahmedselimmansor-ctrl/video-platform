variable "project_id" {
  description = "GCP project ID."
  type        = string
}

variable "region" {
  description = "Primary region for regional resources."
  type        = string
  default     = "us-central1"
}

variable "environment" {
  description = "Deployment environment."
  type        = string

  validation {
    condition     = contains(["dev", "staging", "prod"], var.environment)
    error_message = "environment must be one of: dev, staging, prod."
  }
}

variable "domain_names" {
  description = "Domains served by the global load balancer."
  type        = list(string)
  default     = ["api.shany.app", "shany.app", "cdn.shany.app"]
}

variable "spanner_instance_config" {
  description = <<-EOT
    Spanner instance configuration.

    A multi-region config gives externally-consistent reads close to every user
    and survives a region loss, at the cost of a cross-region Paxos round trip
    on every write (~50-100ms). That trade is right for account and ownership
    data and wrong for counters, which is why counters live in Bigtable.
  EOT
  type        = string
  default     = "nam-eur-asia1"
}

variable "spanner_processing_units" {
  description = <<-EOT
    Spanner capacity, in processing units. 1000 PU = 1 node.

    Below 1000 PU the instance runs at reduced availability, so production
    starts at 1000 regardless of load. The autoscaler takes it from there.
  EOT
  type        = number
  default     = 1000

  validation {
    condition     = var.spanner_processing_units >= 100 && var.spanner_processing_units % 100 == 0
    error_message = "processing_units must be at least 100 and a multiple of 100."
  }
}

variable "network_tier" {
  description = <<-EOT
    PREMIUM is required for the global anycast VIP — Standard Tier only
    supports regional load balancers, which would force DNS-based failover.
    See docs/adr/0002-premium-tier.md.
  EOT
  type        = string
  default     = "PREMIUM"

  validation {
    condition     = var.network_tier == "PREMIUM"
    error_message = "The global load balancer requires PREMIUM network tier."
  }
}
