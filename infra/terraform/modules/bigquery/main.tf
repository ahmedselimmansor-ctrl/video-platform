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
  dataset_id = "shany_analytics_${var.environment}"
  location   = var.region

  friendly_name = "Shany analytics (${var.environment})"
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

  # Clustering on the two columns every query narrows by. Ordering matters:
  # video_id is the more selective prefix.
  clustering = ["video_id", "country"]

  schema = jsonencode([
    { name = "event_id", type = "STRING", mode = "REQUIRED", description = "Idempotency key; duplicates are collapsed downstream." },
    { name = "event_time", type = "TIMESTAMP", mode = "REQUIRED", description = "Client event time, watermarked by Dataflow." },
    { name = "ingest_time", type = "TIMESTAMP", mode = "REQUIRED", description = "Pipeline arrival, for measuring lateness." },
    { name = "video_id", type = "STRING", mode = "REQUIRED" },
    { name = "user_id", type = "STRING", mode = "NULLABLE", description = "Null for signed-out viewers." },
    { name = "session_id", type = "STRING", mode = "REQUIRED" },
    { name = "position_seconds", type = "FLOAT", mode = "REQUIRED", description = "Playhead at heartbeat." },
    { name = "watched_seconds", type = "FLOAT", mode = "REQUIRED", description = "Delta since the previous heartbeat." },
    { name = "quality", type = "STRING", mode = "NULLABLE", description = "Rendition label, e.g. 1080p." },
    { name = "rebuffer_count", type = "INTEGER", mode = "NULLABLE" },
    { name = "country", type = "STRING", mode = "NULLABLE", description = "Edge-resolved; never a raw IP." },
    { name = "device_type", type = "STRING", mode = "NULLABLE" },
  ])

  labels = var.labels

  lifecycle {
    # A schema change here is a pipeline change. Dropping a column out from
    # under a running Dataflow job fails every insert until it redeploys.
    prevent_destroy = true
  }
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
        SUM(watched_seconds)                    AS total_watch_seconds,
        SAFE_DIVIDE(SUM(watched_seconds), COUNT(DISTINCT session_id)) AS avg_watch_seconds,
        SUM(COALESCE(rebuffer_count, 0))        AS rebuffers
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
