variable "project_id" { type = string }
variable "environment" { type = string }
variable "instance_config" { type = string }
variable "processing_units" { type = number }
variable "labels" { type = map(string) }

resource "google_spanner_instance" "main" {
  name         = "video-platform-${var.environment}"
  project      = var.project_id
  config       = var.instance_config
  display_name = "Video Platform ${var.environment}"

  processing_units = var.processing_units

  autoscaling_config {
    autoscaling_limits {
      min_processing_units = var.processing_units
      max_processing_units = var.processing_units * 10
    }

    autoscaling_targets {
      # 65% is Google's recommended ceiling for high-priority CPU on a
      # multi-region instance: above it, latency starts climbing before the
      # autoscaler has finished reacting.
      high_priority_cpu_utilization_percent = 65
      # Storage headroom matters because a split cannot be created instantly;
      # 22.5% spare keeps compaction ahead of ingest.
      storage_utilization_percent = 75
    }
  }

  labels = var.labels

  lifecycle {
    prevent_destroy = true
  }
}

resource "google_spanner_database" "main" {
  instance = google_spanner_instance.main.name
  name     = "video-platform-db"
  project  = var.project_id

  # The schema is applied from files rather than inline so it is reviewable as
  # SQL and diffable independently of the Terraform.
  ddl = [
    for file in fileset("${path.module}/schema", "*.sql") :
    file("${path.module}/schema/${file}")
  ]

  version_retention_period = "7d"

  # Point-in-time recovery within the retention window. This is the recovery
  # path for an application bug that corrupts data — a backup taken after the
  # bug ran is not a recovery path.
  database_dialect = "GOOGLE_STANDARD_SQL"

  deletion_protection = var.environment == "prod"
}

# Daily backups with a 30-day retention. Distinct from PITR: PITR covers the
# last week at second granularity, backups cover the case where the mistake was
# noticed a month later.
resource "google_spanner_backup_schedule" "daily" {
  count = var.environment == "prod" ? 1 : 0

  instance = google_spanner_instance.main.name
  database = google_spanner_database.main.name
  name     = "daily-backup"
  project  = var.project_id

  retention_duration = "2592000s"

  spec {
    cron_spec {
      # 04:00 UTC, outside the Friday-Sunday evening peak in every market we
      # serve.
      text = "0 4 * * *"
    }
  }

  full_backup_spec {}
}

output "instance_name" {
  value = google_spanner_instance.main.name
}

output "database_name" {
  value = google_spanner_database.main.name
}
