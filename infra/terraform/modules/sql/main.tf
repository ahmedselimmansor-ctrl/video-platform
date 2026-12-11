variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }
variable "network_id" { type = string }
variable "tier" {
  description = "Machine type. Regional HA requires at least db-custom-2-7680."
  type        = string
  default     = "db-custom-4-15360"
}
variable "disk_size_gb" {
  type    = number
  default = 100
}

locals {
  is_prod = var.environment == "prod"

  # One logical database per service. They share an instance for cost and
  # operational simplicity, but never share a schema: a service reaches its own
  # database only, so a bad migration in one cannot corrupt another, and any of
  # them can be lifted onto a dedicated instance later without a code change.
  databases = {
    identity   = "video_platform_identity"
    video      = "video_platform_video"
    upload     = "video_platform_upload"
    transcode  = "video_platform_transcode"
    engagement = "video_platform_engagement"
  }
}

resource "google_sql_database_instance" "primary" {
  project = var.project_id
  name    = "video-platform-pg-${var.environment}"
  region  = var.region

  database_version = "POSTGRES_16"

  # Cloud SQL keeps the instance after a `terraform destroy` unless this is
  # false. Leaving it true in prod is the difference between a fat-fingered
  # destroy being an outage and being permanent data loss.
  deletion_protection = local.is_prod

  settings {
    tier              = var.tier
    availability_type = local.is_prod ? "REGIONAL" : "ZONAL"
    disk_type         = "PD_SSD"
    disk_size         = var.disk_size_gb

    # Storage that cannot grow turns a traffic spike into a write outage that
    # no amount of application resilience can absorb.
    disk_autoresize       = true
    disk_autoresize_limit = var.disk_size_gb * 10

    edition = "ENTERPRISE"

    backup_configuration {
      enabled = true
      # PITR. Without WAL archiving the recovery granularity is the nightly
      # backup, so a bad migration at noon costs a day of writes.
      point_in_time_recovery_enabled = true
      start_time                     = "03:00"
      location                       = var.region
      transaction_log_retention_days = local.is_prod ? 7 : 1

      backup_retention_settings {
        retained_backups = local.is_prod ? 30 : 7
        retention_unit   = "COUNT"
      }
    }

    ip_configuration {
      # Private IP only. A database reachable from the internet is one
      # credential leak away from being read by anyone.
      ipv4_enabled                                  = false
      private_network                               = var.network_id
      enable_private_path_for_google_cloud_services = true
      ssl_mode                                      = "ENCRYPTED_ONLY"
    }

    maintenance_window {
      day          = 7 # Sunday
      hour         = 4
      update_track = local.is_prod ? "stable" : "canary"
    }

    insights_config {
      query_insights_enabled  = true
      query_string_length     = 1024
      record_application_tags = true
      record_client_address   = false # PII; the tag identifies the service already
    }

    database_flags {
      # Surface anything slow enough for a user to notice, without logging
      # every statement and turning the log bill into the largest line item.
      name  = "log_min_duration_statement"
      value = "500"
    }
    database_flags {
      name  = "max_connections"
      value = "800"
    }

    user_labels = var.labels
  }

  lifecycle {
    # An in-place tier change restarts the instance. That is a legitimate
    # operation, but it should be a deliberate one, not a side effect of an
    # unrelated apply.
    ignore_changes = [settings[0].disk_size]
  }
}

resource "google_sql_database" "databases" {
  for_each = local.databases

  project  = var.project_id
  name     = each.value
  instance = google_sql_database_instance.primary.name

  # Explicit rather than inherited from the instance template: collation
  # affects index ordering, and discovering a mismatch after data exists means
  # a reindex.
  charset   = "UTF8"
  collation = "en_US.UTF8"
}

# One Postgres role per service, so a leaked credential reaches one database.
resource "random_password" "users" {
  for_each = local.databases

  length  = 32
  special = false # Avoids URL-encoding hazards in the DSN
}

resource "google_sql_user" "users" {
  for_each = local.databases

  project  = var.project_id
  name     = "video_platform_${each.key}"
  instance = google_sql_database_instance.primary.name
  password = random_password.users[each.key].result
}

# search-service reads the video schema but must never write to it. A separate
# role is the enforcement: scoping by convention inside one shared credential
# lasts exactly until someone adds an UPDATE and nothing rejects it. The SELECT
# grants themselves are applied by the video-service migration, since only the
# schema owner can grant on its own tables.
resource "random_password" "video_readonly" {
  length  = 32
  special = false
}

resource "google_sql_user" "video_readonly" {
  project  = var.project_id
  name     = "video_platform_video_ro"
  instance = google_sql_database_instance.primary.name
  password = random_password.video_readonly.result
}

output "video_readonly_url" {
  sensitive = true
  value = format(
    "postgres://%s:%s@%s:5432/%s?sslmode=require",
    google_sql_user.video_readonly.name,
    random_password.video_readonly.result,
    google_sql_database_instance.primary.private_ip_address,
    local.databases["video"],
  )
}

output "instance_name" {
  value = google_sql_database_instance.primary.name
}

output "connection_name" {
  value = google_sql_database_instance.primary.connection_name
}

output "private_ip" {
  value = google_sql_database_instance.primary.private_ip_address
}

# The DSNs each service reads from Secret Manager. Marked sensitive so they do
# not land in plan output or CI logs.
output "database_urls" {
  sensitive = true
  value = {
    for key, db in local.databases :
    key => format(
      "postgres://%s:%s@%s:5432/%s?sslmode=require",
      google_sql_user.users[key].name,
      random_password.users[key].result,
      google_sql_database_instance.primary.private_ip_address,
      db,
    )
  }
}
