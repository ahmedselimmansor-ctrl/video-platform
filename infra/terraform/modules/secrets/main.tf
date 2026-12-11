variable "project_id" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }

variable "database_urls" {
  description = "Per-service DSNs from the sql module."
  type        = map(string)
  sensitive   = true
}
variable "video_readonly_url" {
  type      = string
  sensitive = true
}
variable "redis_url" {
  type      = string
  sensitive = true
}
variable "accessors" {
  description = "Secret short-name to the service account emails allowed to read it."
  type        = map(list(string))
  default     = {}
}

/**
 * Secret Manager is the source of truth; the Kubernetes Secrets the manifests
 * reference (video-platform-db, video-platform-redis, video-platform-signing-key, video-platform-cdn) are synced
 * from here. See `make secrets-sync`.
 *
 * There are two kinds of secret in this module, and the difference matters:
 *
 *   Derived — the database and Redis DSNs. Terraform created the instances and
 *   the credentials, so it already holds these values and writing the version
 *   here adds no exposure that the state file did not already have.
 *
 *   Externally supplied — the JWT signing keys and the CDN signing key. These
 *   are containers only: Terraform creates the secret and the IAM around it and
 *   never learns the value. Passing them through a Terraform variable would
 *   write a token-minting key into a GCS state object that far more people can
 *   read than should ever see it.
 */
locals {
  derived = merge(
    { for svc, url in var.database_urls : "video-platform-db-${svc}-url" => url },
    {
      "video-platform-db-video-readonly-url" = var.video_readonly_url
      "video-platform-redis-url"             = var.redis_url
    },
  )

  external = {
    "video-platform-signing-key-private-pem" = "RS256 private key that signs access tokens."
    "video-platform-signing-key-public-pem"  = "Public half, published as JWKS."
    "video-platform-cdn-signing-key"         = "HMAC key for signed Media CDN URLs."
  }

  all_ids = concat(keys(local.derived), keys(local.external))
}

resource "google_secret_manager_secret" "derived" {
  for_each = local.derived

  project   = var.project_id
  secret_id = "${each.key}-${var.environment}"

  replication {
    auto {}
  }

  labels = merge(var.labels, { origin = "terraform-derived" })
}

resource "google_secret_manager_secret_version" "derived" {
  for_each = local.derived

  secret      = google_secret_manager_secret.derived[each.key].id
  secret_data = each.value

  # Rotating a DSN means adding a version, not destroying the old one: pods
  # hold the previous value until they restart, and disabling it immediately
  # would break every one of them mid-request.
  deletion_policy = "ABANDON"
}

resource "google_secret_manager_secret" "external" {
  for_each = local.external

  project   = var.project_id
  secret_id = "${each.key}-${var.environment}"

  replication {
    auto {}
  }

  labels = merge(var.labels, { origin = "supplied-out-of-band" })

  lifecycle {
    # Running pods read these. Destroying one takes them down at their next
    # restart, long after the apply that removed it looked successful.
    prevent_destroy = true
  }
}

locals {
  secret_ids = merge(
    { for k, v in google_secret_manager_secret.derived : k => v.secret_id },
    { for k, v in google_secret_manager_secret.external : k => v.secret_id },
  )
}

# Access is granted per secret. A pod that needs the CDN key has no reason to
# be able to read the token-signing key, and "they are all in the same project"
# is not an access control.
resource "google_secret_manager_secret_iam_member" "accessors" {
  for_each = merge([
    for short_name, members in var.accessors : {
      for member in members : "${short_name}:${member}" => {
        short_name = short_name
        member     = member
      }
    }
  ]...)

  project   = var.project_id
  secret_id = local.secret_ids[each.value.short_name]
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${each.value.member}"
}

output "secret_ids" {
  description = "Short name to fully-qualified Secret Manager secret id."
  value       = local.secret_ids
}

output "externally_supplied" {
  description = "Secrets Terraform created empty; they need a version before deploy."
  value       = [for k, v in google_secret_manager_secret.external : v.secret_id]
}
