variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }
variable "network_id" { type = string }
variable "memory_size_gb" {
  type    = number
  default = 5
}

locals {
  is_prod = var.environment == "prod"
}

/**
 * Redis backs rate limiting, idempotency keys, and the gateway's hot caches.
 *
 * Every one of those fails open in the application, which is what makes a
 * single instance acceptable outside prod: losing Redis costs enforcement and
 * cache hit rate, not correctness. In prod the failure mode is still not
 * benign — an unlimited request rate reaching the services behind it is how a
 * cache outage becomes a database outage — so it runs with a replica.
 */
resource "google_redis_instance" "cache" {
  project        = var.project_id
  name           = "video-platform-cache-${var.environment}"
  region         = var.region
  tier           = local.is_prod ? "STANDARD_HA" : "BASIC"
  memory_size_gb = var.memory_size_gb

  authorized_network = var.network_id
  connect_mode       = "PRIVATE_SERVICE_ACCESS"

  redis_version = "REDIS_7_2"
  display_name  = "Video Platform cache and rate-limit store (${var.environment})"

  auth_enabled            = true
  transit_encryption_mode = "SERVER_AUTHENTICATION"

  # These are caches and short-lived counters, not a system of record. Evicting
  # the least recently used key under pressure is correct; refusing writes
  # would take rate limiting down exactly when it is needed most.
  redis_configs = {
    maxmemory-policy = "allkeys-lru"
  }

  # Read replicas only apply to STANDARD_HA and require >=5GB.
  replica_count      = local.is_prod ? 1 : 0
  read_replicas_mode = local.is_prod ? "READ_REPLICAS_ENABLED" : "READ_REPLICAS_DISABLED"

  maintenance_policy {
    weekly_maintenance_window {
      day = "SUNDAY"
      start_time {
        hours   = 5
        minutes = 0
      }
    }
  }

  labels = var.labels
}

output "host" {
  value = google_redis_instance.cache.host
}

output "redis_url" {
  sensitive = true
  value     = "redis://:${google_redis_instance.cache.auth_string}@${google_redis_instance.cache.host}:${google_redis_instance.cache.port}"
}
