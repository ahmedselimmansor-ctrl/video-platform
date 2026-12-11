variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }
variable "dataflow_service_account" {
  description = "Service account the Dataflow pipeline writes with."
  type        = string
  default     = ""
}

/**
 * The analytics sink. Dataflow reads `watch.events` off Pub/Sub, windows it,
 * and writes here; recommendation-service and the creator dashboards read it.
 *
 * This is deliberately downstream of everything serving: no request path ever
 * queries BigQuery, because a query planner that can take thirty seconds has
 * no business behind a user-facing latency budget.
 */
resource "google_bigquery_dataset" "analytics" {
  project    = var.project_id
  dataset_id = "video_platform_analytics_${var.environment}"
  location   = var.region

  friendly_name = "Video Platform analytics (${var.environment})"
  description   = "Watch events, engagement rollups, and creator reporting."

  # Raw event tables set their own partition expiration; this is the backstop
  # for anything created without one.
  default_partition_expiration_ms = 365 * 24 * 60 * 60 * 1000

  delete_contents_on_destroy = var.environment != "prod"

  labels = var.labels
}

resource "google_bigquery_table" "watch_events" {
  project    = var.project_id
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  table_id   = "watch_events"

  description = "One row per watch heartbeat, streamed in by Dataflow."

  # Partitioning is what keeps a full-table scan from being the default. Every
  # query in the dashboards filters on event_time, so an unpartitioned table
  # would bill the entire history on each one.
  time_partitioning {
    type          = "DAY"
    field         = "event_time"
    expiration_ms = 400 * 24 * 60 * 60 * 1000 # 13 months, for year-over-year
  }

  require_partition_filter = true

  # Clustering on the two columns queries narrow by. Ordering matters:
  # video_id is the more selective prefix, and it is what the creator
  # dashboards filter on. user_id second serves the per-viewer reads the
  # recommendation training pipeline does.
  clustering = ["video_id", "user_id"]

  schema = jsonencode([
    { name = "event_id", type = "STRING", mode = "REQUIRED", description = "Client-generated; the dedup key." },
    { name = "event_time", type = "TIMESTAMP", mode = "REQUIRED", description = "Producer clock, watermarked by Dataflow." },
    { name = "ingest_time", type = "TIMESTAMP", mode = "REQUIRED", description = "Pipeline arrival. The gap from event_time is the lateness measure." },
    { name = "user_id", type = "STRING", mode = "NULLABLE", description = "Null for anonymous viewers." },
    { name = "video_id", type = "STRING", mode = "REQUIRED" },
    { name = "session_id", type = "STRING", mode = "REQUIRED" },
    { name = "watch_ms", type = "INTEGER", mode = "NULLABLE", description = "Watch time in this sample." },
    { name = "position_ms", type = "INTEGER", mode = "NULLABLE", description = "Playhead at the beacon." },
    { name = "rendition", type = "STRING", mode = "NULLABLE", description = "e.g. 720p." },
    { name = "buffering_ms", type = "INTEGER", mode = "NULLABLE" },
    { name = "startup_ms", type = "INTEGER", mode = "NULLABLE", description = "Join time; only on a session's first beacon." },
    { name = "device_type", type = "STRING", mode = "NULLABLE" },
    { name = "country", type = "STRING", mode = "NULLABLE", description = "Edge-resolved; never a raw IP." },
    { name = "referrer", type = "STRING", mode = "NULLABLE" },
  ])

  labels = var.labels

  lifecycle {
    # A schema change here is a pipeline change. Dropping a column out from
    # under a running Dataflow job fails every insert until it redeploys.
    prevent_destroy = true
  }
}

/**
 * Rows the pipeline could not parse or validate.
 *
 * A dropped event is indistinguishable from one that was never sent, which
 * makes a producer bug invisible from the warehouse side. Landing them here
 * instead means "ingest is fine, the producer is broken" is a query rather
 * than an investigation.
 */
resource "google_bigquery_table" "watch_events_dead_letter" {
  project    = var.project_id
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  table_id   = "watch_events_dead_letter"

  description = "Malformed watch events, with the reason they were rejected."

  time_partitioning {
    type = "DAY"
    # Short. This table is for debugging a live problem, not for history, and
    # it holds raw producer payloads that may carry more than the parsed table
    # would have kept.
    expiration_ms = 14 * 24 * 60 * 60 * 1000
  }

  schema = jsonencode([
    { name = "payload", type = "STRING", mode = "NULLABLE", description = "Raw message, truncated to 4 KiB." },
    { name = "error", type = "STRING", mode = "REQUIRED", description = "Why it was rejected." },
  ])

  labels = var.labels
}

# A view is the read surface the dashboards and recommendation-service use, so
# the partition filter is satisfied once here rather than in every caller.
resource "google_bigquery_table" "daily_video_stats" {
  project    = var.project_id
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  table_id   = "daily_video_stats"

  description = "Per-video daily rollup. Query this, not watch_events."

  view {
    use_legacy_sql = false
    query          = <<-SQL
      SELECT
        DATE(event_time)                        AS day,
        video_id,
        COUNT(DISTINCT session_id)              AS sessions,
        COUNT(DISTINCT user_id)                 AS signed_in_viewers,
        SUM(watch_ms) / 1000                    AS total_watch_seconds,
        SAFE_DIVIDE(SUM(watch_ms) / 1000, COUNT(DISTINCT session_id)) AS avg_watch_seconds,
        SUM(COALESCE(buffering_ms, 0))          AS total_buffering_ms,
        -- Startup is reported once per session, so this averages over sessions
        -- rather than samples. p95 rather than the mean: join time is
        -- long-tailed, and the mean hides the sessions that gave up.
        APPROX_QUANTILES(startup_ms, 100)[OFFSET(95)] AS p95_startup_ms
      FROM `${var.project_id}.${google_bigquery_dataset.analytics.dataset_id}.watch_events`
      WHERE event_time >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 400 DAY)
      GROUP BY day, video_id
    SQL
  }

  labels = var.labels
}

resource "google_bigquery_dataset_iam_member" "dataflow_writer" {
  count = var.dataflow_service_account == "" ? 0 : 1

  project    = var.project_id
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  role       = "roles/bigquery.dataEditor"
  member     = "serviceAccount:${var.dataflow_service_account}"
}

output "dataset_id" {
  value = google_bigquery_dataset.analytics.dataset_id
}

output "watch_events_table" {
  value = "${var.project_id}.${google_bigquery_dataset.analytics.dataset_id}.${google_bigquery_table.watch_events.table_id}"
}

/**
 * Staging for the Dataflow job.
 *
 * Separate from the media buckets: this holds job graphs and temp spill, has a
 * short lifecycle, and nothing serving ever reads it. Mixing it into a media
 * bucket would put throwaway pipeline state behind a CDN origin.
 */
resource "google_storage_bucket" "dataflow" {
  project  = var.project_id
  name     = "${var.project_id}-dataflow-${var.environment}"
  location = var.region

  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  lifecycle_rule {
    condition { age = 7 }
    action { type = "Delete" }
  }

  force_destroy = var.environment != "prod"

  labels = var.labels
}

# The identity the streaming job runs as. A dedicated account rather than the
# default Compute Engine one, which is project-editor by default and would give
# the pipeline write access to everything in the project.
resource "google_service_account" "dataflow" {
  project      = var.project_id
  account_id   = "video-platform-dataflow-${var.environment}"
  display_name = "Video Platform Dataflow (${var.environment})"
}

resource "google_project_iam_member" "dataflow_worker" {
  project = var.project_id
  role    = "roles/dataflow.worker"
  member  = "serviceAccount:${google_service_account.dataflow.email}"
}

resource "google_storage_bucket_iam_member" "dataflow_staging" {
  bucket = google_storage_bucket.dataflow.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.dataflow.email}"
}

# Scoped to this dataset. dataEditor at project level would let the pipeline
# write to any table in the warehouse, including tables it does not produce.
resource "google_bigquery_dataset_iam_member" "dataflow_writer_sa" {
  project    = var.project_id
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  role       = "roles/bigquery.dataEditor"
  member     = "serviceAccount:${google_service_account.dataflow.email}"
}

output "dataflow_service_account" {
  value = google_service_account.dataflow.email
}

output "dataflow_bucket" {
  value = google_storage_bucket.dataflow.name
}

output "dead_letter_table" {
  value = "${var.project_id}.${google_bigquery_dataset.analytics.dataset_id}.${google_bigquery_table.watch_events_dead_letter.table_id}"
}
