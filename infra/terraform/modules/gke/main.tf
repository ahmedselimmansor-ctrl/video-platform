variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "network_id" { type = string }
variable "subnetwork_id" { type = string }
variable "pods_range" { type = string }
variable "services_range" { type = string }
variable "labels" { type = map(string) }

/**
 * GKE Autopilot.
 *
 * Autopilot removes node pools, node upgrades, and bin-packing from our
 * operational surface entirely, and bills per pod rather than per node. The
 * trade is less control — no DaemonSets that need host access, no privileged
 * containers, no custom node images. Nothing in this platform needs any of
 * those, so the trade is free.
 */
resource "google_container_cluster" "primary" {
  provider = google-beta

  name     = "video-platform-${var.environment}"
  location = var.region
  project  = var.project_id

  enable_autopilot = true

  network    = var.network_id
  subnetwork = var.subnetwork_id

  # VPC-native. Alias IPs let the load balancer target pods directly through a
  # network endpoint group, removing the extra kube-proxy hop that
  # node-port-based routing forces on every request.
  ip_allocation_policy {
    cluster_secondary_range_name  = var.pods_range
    services_secondary_range_name = var.services_range
  }

  private_cluster_config {
    enable_private_nodes = true
    # A public endpoint with authorized networks, rather than a fully private
    # one: a private endpoint needs a bastion or a VPN for every kubectl call
    # and for CI, which in practice gets worked around insecurely.
    enable_private_endpoint = false
    master_ipv4_cidr_block  = "172.16.0.0/28"
  }

  master_authorized_networks_config {
    dynamic "cidr_blocks" {
      for_each = var.environment == "prod" ? [] : [1]
      content {
        cidr_block   = "0.0.0.0/0"
        display_name = "non-production access"
      }
    }
  }

  # Workload Identity is what removes service-account JSON keys from the
  # platform: a pod's Kubernetes service account maps to a Google one, so there
  # is no long-lived credential to leak, rotate, or accidentally commit.
  workload_identity_config {
    workload_pool = "${var.project_id}.svc.id.goog"
  }

  release_channel {
    channel = var.environment == "prod" ? "STABLE" : "REGULAR"
  }

  # Binary Authorization refuses to run an image that was not signed by our
  # build pipeline, which is the control that turns "we scan our images" into
  # something enforced rather than aspirational.
  binary_authorization {
    evaluation_mode = var.environment == "prod" ? "PROJECT_SINGLETON_POLICY_ENFORCE" : "DISABLED"
  }

  security_posture_config {
    mode               = "BASIC"
    vulnerability_mode = "VULNERABILITY_BASIC"
  }

  maintenance_policy {
    recurring_window {
      # Tuesday-Thursday, low-traffic hours: never on a Friday, and never
      # during the Friday-Sunday evening peak documented in the runbook.
      start_time = "2026-01-06T03:00:00Z"
      end_time   = "2026-01-06T09:00:00Z"
      recurrence = "FREQ=WEEKLY;BYDAY=TU,WE,TH"
    }
  }

  logging_config {
    enable_components = ["SYSTEM_COMPONENTS", "WORKLOADS"]
  }

  monitoring_config {
    enable_components = ["SYSTEM_COMPONENTS", "POD", "DEPLOYMENT", "STATEFULSET", "HPA"]
    managed_prometheus { enabled = true }
  }

  deletion_protection = var.environment == "prod"

  resource_labels = var.labels
}

# One Google service account per workload, bound to its Kubernetes service
# account. Per-service accounts mean a compromised pod holds only the
# permissions that service actually needs.
locals {
  workloads = {
    "upload-service"    = ["roles/storage.objectAdmin"]
    "transcode-service" = ["roles/transcoder.admin", "roles/storage.objectAdmin", "roles/pubsub.editor"]
    # pubsub.publisher for the watch-beacon stream that feeds the analytics
    # pipeline. Publisher, not editor: this service writes to one topic and has
    # no business creating or deleting them.
    "engagement-service" = ["roles/bigtable.user", "roles/pubsub.publisher"]
    # subscriber, not editor: feed-service pulls video.published and has no
    # business creating or deleting subscriptions.
    "feed-service" = ["roles/bigtable.user", "roles/redis.viewer", "roles/pubsub.subscriber", "roles/pubsub.publisher"]
    # Both halves of the callback path — consumes transcode outcomes, then
    # announces the result on video.published.
    "video-service" = ["roles/spanner.databaseUser", "roles/pubsub.subscriber", "roles/pubsub.publisher"]
    # No project-wide secretmanager.secretAccessor here. That grant would let
    # identity-service read every secret in the project, including the CDN
    # signing key and every other service's database password. Read access is
    # granted per secret in modules/secrets instead, which is only enforcement
    # if nothing hands out the project-level role alongside it.
    "identity-service"     = ["roles/spanner.databaseUser"]
    "api-gateway"          = ["roles/redis.viewer"]
    "notification-service" = ["roles/pubsub.subscriber"]
    # jobUser to run the watch-signal query, dataViewer to read its results,
    # and redis.viewer for the shared snapshot every replica warms from.
    "recommendation-service" = ["roles/bigquery.jobUser", "roles/bigquery.dataViewer", "roles/redis.viewer"]
    "search-service"         = ["roles/cloudsql.client"]
  }

  workload_role_pairs = merge([
    for workload, roles in local.workloads : {
      for role in roles : "${workload}:${role}" => {
        workload = workload
        role     = role
      }
    }
  ]...)
}

resource "google_service_account" "workload" {
  for_each = local.workloads

  account_id   = "video-platform-${replace(each.key, "-service", "")}"
  display_name = "Video Platform ${each.key}"
  project      = var.project_id
}

resource "google_project_iam_member" "workload" {
  for_each = local.workload_role_pairs

  project = var.project_id
  role    = each.value.role
  member  = "serviceAccount:${google_service_account.workload[each.value.workload].email}"
}

resource "google_service_account_iam_member" "workload_identity" {
  for_each = local.workloads

  service_account_id = google_service_account.workload[each.key].name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${var.project_id}.svc.id.goog[video-platform/${each.key}]"
}

output "cluster_name" {
  value = google_container_cluster.primary.name
}

output "cluster_endpoint" {
  value     = google_container_cluster.primary.endpoint
  sensitive = true
}

output "gateway_neg_name" {
  description = "NEG the load balancer targets. Created by the Gateway API resource in infra/k8s."
  value       = "video-platform-gateway-neg"
}

output "service_account_emails" {
  value = { for k, v in google_service_account.workload : k => v.email }
}
