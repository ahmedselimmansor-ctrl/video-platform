variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }
variable "workload_service_accounts" {
  description = "Service account emails that pull images."
  type        = map(string)
  default     = {}
}

# The registry `make push` targets and GKE pulls from.
resource "google_artifact_registry_repository" "videoplatform" {
  provider = google-beta

  project       = var.project_id
  location      = var.region
  repository_id = "video-platform"
  format        = "DOCKER"
  description   = "Container images for the Video Platform."

  docker_config {
    # Tags stay mutable so `:latest` works during development. Production
    # deploys pin the digest via the image tag in the kustomize overlay, which
    # is the guarantee that matters — immutable tags here would only break the
    # dev loop without adding to it.
    immutable_tags = false
  }

  # Untagged images are build intermediates and rebase leftovers. Without this
  # they accumulate forever and quietly become the largest line on the bill.
  cleanup_policies {
    id     = "delete-untagged"
    action = "DELETE"
    condition {
      tag_state  = "UNTAGGED"
      older_than = "604800s" # 7 days
    }
  }

  # Keep the last 20 of every tagged image so a rollback target always exists.
  # Deleting by age instead would eventually strand a service that has not
  # deployed in a while with nothing to roll back to.
  cleanup_policies {
    id     = "keep-recent-tagged"
    action = "KEEP"
    most_recent_versions {
      keep_count = 20
    }
  }

  labels = var.labels
}

# Pull access for every workload. Reader, not writer: a compromised pod must
# not be able to push an image that the next deploy would then run.
resource "google_artifact_registry_repository_iam_member" "pullers" {
  for_each = var.workload_service_accounts

  project    = var.project_id
  location   = google_artifact_registry_repository.videoplatform.location
  repository = google_artifact_registry_repository.videoplatform.name
  role       = "roles/artifactregistry.reader"
  member     = "serviceAccount:${each.value}"
}

output "repository_url" {
  value = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.videoplatform.repository_id}"
}
