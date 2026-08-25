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
    "transcoder.events" = {
      # Written by the Transcoder API service agent, not by us. Each job names
      # this topic in its pubsubDestination; without that the API completes
      # jobs and tells nobody, and there is no polling fallback.
      ordered   = false
      retention = "604800s" # 7 days
    }
    "video.published" = {
      # Emitted by video-service once a video is playable. Distinct from
      # video.transcoded because that event comes from transcode-service, which
      # knows renditions and durations but not who owns the video or what it is
      # called — and a feed row needs a title and a thumbnail. Having
      # feed-service call back for each event would put video-service in the
      # fan-out path instead.
      ordered   = true
      retention = "604800s" # 7 days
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
    # transcode-service consumes Transcoder API job state changes here. Note
    # the topic: these are the API's own notifications, shaped
    # {job_id, state}, and nothing like the {video_id, renditions, ...} events
    # this service *publishes* to video.transcoded once it has handled one.
    # Pointing this at video.transcoded would feed the service its own output
    # and leave real completions unconsumed.
    "transcoder-events-sub" = {
      topic = "transcoder.events"
      # Completion handling writes renditions and flips status; 60s leaves room
      # for a slow Postgres write without the message being redelivered
      # underneath it.
      ack    = 60
      filter = ""
    }
    "video-transcoded-video-sub" = {
      topic  = "video.transcoded"
      ack    = 30
      filter = ""
    }
    "video-published-feed-sub" = {
      topic = "video.published"
      ack   = 60
      # Public videos only. A private or unlisted upload must not appear in a
      # subscriber's feed, and filtering server-side keeps those messages off
      # the wire rather than relying on every consumer to remember the check.
      filter = "attributes.visibility = \"public\""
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
    "engagement-reaction-notify-sub" = {
      topic = "engagement.reaction"
      ack   = 30
      # Likes only. A dislike is not a notification, and a withdrawal is the
      # absence of one — filtering server-side keeps both off the wire instead
      # of delivering every reaction for the consumer to discard.
      filter = "attributes.reaction = \"like\""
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

# The Transcoder API publishes job notifications as its own service agent, not
# as any workload identity. Without this grant the API accepts the job, runs it,
# and silently fails to deliver the completion — which looks exactly like a
# transcoder that never finishes.
data "google_project" "current" {
  project_id = var.project_id
}

resource "google_pubsub_topic_iam_member" "transcoder_agent_publisher" {
  project = var.project_id
  topic   = google_pubsub_topic.topics["transcoder.events"].name
  role    = "roles/pubsub.publisher"
  member  = "serviceAccount:service-${data.google_project.current.number}@gcp-sa-transcoder.iam.gserviceaccount.com"
}
