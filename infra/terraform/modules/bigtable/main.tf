variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }

resource "google_bigtable_instance" "main" {
  name    = "video-platform-${var.environment}"
  project = var.project_id

  # Primary cluster. Counter writes are routed here exclusively — see the
  # app profile below for why.
  cluster {
    cluster_id   = "video-platform-${var.environment}-c1"
    zone         = "${var.region}-b"
    storage_type = "SSD"

    autoscaling_config {
      min_nodes  = var.environment == "prod" ? 3 : 1
      max_nodes  = var.environment == "prod" ? 30 : 3
      cpu_target = 70
    }
  }

  # Second cluster for read failover. Reads route multi-cluster; writes do not.
  dynamic "cluster" {
    for_each = var.environment == "prod" ? [1] : []
    content {
      cluster_id   = "video-platform-${var.environment}-c2"
      zone         = "us-east1-c"
      storage_type = "SSD"

      autoscaling_config {
        min_nodes  = 3
        max_nodes  = 30
        cpu_target = 70
      }
    }
  }

  deletion_protection = var.environment == "prod"
  labels              = var.labels
}

/**
 * Read profile: multi-cluster routing, so a cluster failure is transparent to
 * readers.
 */
resource "google_bigtable_app_profile" "reads" {
  instance       = google_bigtable_instance.main.name
  app_profile_id = "reads"
  project        = var.project_id

  multi_cluster_routing_use_any = true
  description                   = "Reads: automatic failover between clusters."

  ignore_warnings = true
}

/**
 * Counter profile: single-cluster routing, deliberately.
 *
 * Counters are written with ReadModifyWrite, which is atomic per row on one
 * cluster. Bigtable replication is last-write-wins per cell, so two clusters
 * each applying a +1 converge to +1 rather than +2 — concurrent increments are
 * silently lost. Pinning writes to one cluster is what makes the counters
 * correct. See docs/02-data-model.md#replication.
 */
resource "google_bigtable_app_profile" "counters" {
  instance       = google_bigtable_instance.main.name
  app_profile_id = "counters"
  project        = var.project_id

  single_cluster_routing {
    cluster_id                 = "video-platform-${var.environment}-c1"
    allow_transactional_writes = true
  }

  description     = "Counter writes: single cluster, so ReadModifyWrite stays atomic."
  ignore_warnings = true
}

resource "google_bigtable_table" "video_counters" {
  name          = "video_counters"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  column_family { family = "c" }

  # Row key: {reverse(video_id)}#{metric}. The reversal spreads
  # sequentially-allocated IDs across tablets; without it a batch of videos
  # created in the same second shares a prefix and hammers one tablet.
  change_stream_retention = "24h0m0s"
}

resource "google_bigtable_table" "watch_history" {
  name          = "watch_history"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  # Row key: {user_id}#{reverse_ts}, so "newest first" is a forward range scan
  # with a limit — no sort, no filter.
  column_family { family = "w" }
}

resource "google_bigtable_table" "watch_progress" {
  name          = "watch_progress"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  # Point lookup per (user, video), unlike history's range scan.
  column_family { family = "w" }
}

resource "google_bigtable_table" "user_feed" {
  name          = "user_feed"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  column_family { family = "f" }
}

resource "google_bigtable_table" "video_views_ts" {
  name          = "video_views_ts"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  # Row key: {shard:2}#{video_id}#{reverse_ts_minute}. The shard prefix keeps a
  # viral video's per-minute writes off a single tablet.
  column_family { family = "v" }
}

# The subscription graph, stored twice under two prefixes.
#
# "sub#{subscriber}#{channel}" answers "what does this user follow" and
# "chan#{channel}#{subscriber}" answers "who follows this channel". Both are hot
# paths — the first on every feed read, the second on every fan-out — and one
# row key cannot serve both.
resource "google_bigtable_table" "subscriptions" {
  name          = "subscriptions"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  column_family { family = "s" }
}

# Uploads from channels above the fan-out threshold. These were never written
# into subscriber feeds, so read-time merge finds them here instead.
resource "google_bigtable_table" "channel_uploads" {
  name          = "channel_uploads"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  column_family { family = "u" }
}

# Row key: {country}#{rank:04d}. The rank is in the key, so a forward scan
# returns the ranking without a sort.
resource "google_bigtable_table" "trending" {
  name          = "trending"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  column_family { family = "t" }
}

resource "google_bigtable_table" "event_dedup" {
  name          = "event_dedup"
  instance_name = google_bigtable_instance.main.name
  project       = var.project_id

  column_family { family = "d" }
}

/**
 * Garbage-collection policies.
 *
 * These are the retention story. Without them every cell version is kept
 * forever and the instance grows without bound — most commonly noticed as a
 * storage bill rather than as a correctness problem.
 */
resource "google_bigtable_gc_policy" "counters_total" {
  instance_name = google_bigtable_instance.main.name
  table         = google_bigtable_table.video_counters.name
  column_family = "c"
  project       = var.project_id

  # Running totals: one version, kept indefinitely.
  max_version { number = 1 }

  deletion_policy = "ABANDON"
}

resource "google_bigtable_gc_policy" "history_retention" {
  instance_name = google_bigtable_instance.main.name
  table         = google_bigtable_table.watch_history.name
  column_family = "w"
  project       = var.project_id

  gc_rules = jsonencode({
    mode = "union"
    rules = [
      { max_version = 1 },
      # Two years of watch history. Long enough to be useful to the viewer,
      # bounded enough to be a defensible retention period.
      { max_age = "17520h" },
    ]
  })

  deletion_policy = "ABANDON"
}

resource "google_bigtable_gc_policy" "feed_retention" {
  instance_name = google_bigtable_instance.main.name
  table         = google_bigtable_table.user_feed.name
  column_family = "f"
  project       = var.project_id

  # A feed row older than 30 days will never be rendered.
  gc_rules = jsonencode({
    mode  = "union"
    rules = [{ max_version = 1 }, { max_age = "720h" }]
  })

  deletion_policy = "ABANDON"
}

resource "google_bigtable_gc_policy" "channel_uploads_retention" {
  instance_name = google_bigtable_instance.main.name
  table         = google_bigtable_table.channel_uploads.name
  column_family = "u"
  project       = var.project_id

  # Read-time fan-out only looks back seven days; beyond that a large channel's
  # upload belongs in search, not in a feed.
  gc_rules = jsonencode({
    mode  = "union"
    rules = [{ max_version = 1 }, { max_age = "168h" }]
  })

  deletion_policy = "ABANDON"
}

resource "google_bigtable_gc_policy" "trending_retention" {
  instance_name = google_bigtable_instance.main.name
  table         = google_bigtable_table.trending.name
  column_family = "t"
  project       = var.project_id

  # The list is rewritten wholesale by the analytics job, so only the newest
  # version of a rank slot is ever read.
  max_version { number = 1 }

  deletion_policy = "ABANDON"
}

# Subscriptions have no age rule: a subscription is valid until the user
# revokes it, and expiring one would silently unfollow people.
resource "google_bigtable_gc_policy" "subscriptions_retention" {
  instance_name = google_bigtable_instance.main.name
  table         = google_bigtable_table.subscriptions.name
  column_family = "s"
  project       = var.project_id

  max_version { number = 1 }

  deletion_policy = "ABANDON"
}

resource "google_bigtable_gc_policy" "dedup_retention" {
  instance_name = google_bigtable_instance.main.name
  table         = google_bigtable_table.event_dedup.name
  column_family = "d"
  project       = var.project_id

  # The dedup window has to outlast the Pub/Sub retry horizon (5 attempts with
  # exponential backoff) or a late redelivery slips through and double-counts.
  # One hour is comfortably beyond it.
  gc_rules = jsonencode({
    mode  = "union"
    rules = [{ max_version = 1 }, { max_age = "1h" }]
  })

  deletion_policy = "ABANDON"
}

output "instance_id" {
  value = google_bigtable_instance.main.name
}
