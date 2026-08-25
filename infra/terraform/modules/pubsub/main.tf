variable "project_id" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }

locals {
  topics = {
    "video.uploaded" = {
      # No ordering: transcode jobs for different videos are independent, and
      # ordering would serialise them for nothing.
      ordered   = false
      retention = "604800s" # 7 days
    }
    "video.transcoded" = {
      # Ordered by video_id so a video's own lifecycle events stay in order,
      # without serialising unrelated videos against each other.
      ordered   = true
      retention = "604800s"
    }
    "engagement.view" = {
      # The highest-volume topic by far. Ordering here would cap throughput per
      # key and buy nothing — views are aggregated, not sequenced.
      ordered   = false
      retention = "86400s" # 1 day
    }
    "engagement.reaction" = {
      ordered   = true
      retention = "604800s"
    }
    "user.subscribed" = {
      ordered   = true
      retention = "604800s"
    }
  }

  subscriptions = {
    "video-uploaded-sub" = {
      topic  = "video.uploaded"
      ack    = 60
      filter = ""
    }
    "video-transcoded-video-sub" = {
      topic  = "video.transcoded"
      ack    = 30
      filter = ""
    }
    "video-transcoded-feed-sub" = {
      topic = "video.transcoded"
      ack   = 60
      # Only published videos need a fan-out; a failed transcode has nothing to
      # distribute, and filtering server-side keeps those messages off the wire.
      filter = "attributes.status = \"ready\""
    }
    "video-transcoded-notify-sub" = {
      topic  = "video.transcoded"
      ack    = 30
      filter = ""
    }
    "engagement-view-sub" = {
      topic  = "engagement.view"
      ack    = 30
      filter = ""
    }
    "user-subscribed-notify-sub" = {
      topic  = "user.subscribed"
      ack    = 30
      filter = ""
    }
  }
}

resource "google_pubsub_topic" "topics" {
  for_each = local.topics

  name    = each.key
  project = var.project_id

  message_retention_duration = each.value.retention
  labels                     = var.labels
}

/**
 * Dead-letter topics.
 *
 * A message here is a bug, not a retry. It is alerted on rather than silently
 * dropped, and replayed with tools/dlq-replay once the cause is fixed — which
 * is safe because every consumer in the platform is idempotent.
 */
resource "google_pubsub_topic" "dead_letter" {
  for_each = local.topics

  name    = "${each.key}.dlq"
  project = var.project_id

  # 30 days: long enough to notice, triage, fix, and replay without losing the
  # evidence.
  message_retention_duration = "2592000s"
  labels                     = var.labels
}

resource "google_pubsub_subscription" "subscriptions" {
  for_each = local.subscriptions

  name    = each.key
  topic   = google_pubsub_topic.topics[each.value.topic].id
  project = var.project_id

  ack_deadline_seconds = each.value.ack

  # Retain acked messages so a consumer bug can be fixed and the window
  # replayed, rather than the data being gone the instant it was mishandled.
  retain_acked_messages      = true
  message_retention_duration = "604800s"

  filter = each.value.filter

  expiration_policy {
    # Never expire. The default is 31 days of inactivity, which would silently
    # delete a subscription for a feature that is simply quiet.
    ttl = ""
  }

  retry_policy {
    # Exponential backoff with the same shape as the application policy: a
    # struggling downstream should see decreasing pressure, not a constant
    # retry rate.
    minimum_backoff = "10s"
    maximum_backoff = "600s"
  }

  dead_letter_policy {
    dead_letter_topic = google_pubsub_topic.dead_letter[each.value.topic].id
    # Five attempts. Beyond that the failure is structural, and continuing to
    # retry only delays the alert.
    max_delivery_attempts = 5
  }

  enable_message_ordering = local.topics[each.value.topic].ordered

  labels = var.labels
}

# Ordinary subscriptions on the DLQs so an operator can inspect the backlog
# without a special tool.
resource "google_pubsub_subscription" "dead_letter" {
  for_each = local.topics

  name    = "${each.key}.dlq-sub"
  topic   = google_pubsub_topic.dead_letter[each.key].id
  project = var.project_id

  ack_deadline_seconds       = 60
  message_retention_duration = "2592000s"
  retain_acked_messages      = true

  expiration_policy { ttl = "" }

  labels = var.labels
}

output "topic_ids" {
  value = { for k, v in google_pubsub_topic.topics : k => v.id }
}

output "dlq_topic_ids" {
  value = { for k, v in google_pubsub_topic.dead_letter : k => v.id }
}

output "subscription_ids" {
  value = { for k, v in google_pubsub_subscription.subscriptions : k => v.name }
}
