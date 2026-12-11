terraform {
  required_version = ">= 1.9"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.15"
    }
    google-beta = {
      source  = "hashicorp/google-beta"
      version = "~> 6.15"
    }
  }

  # State lives in GCS with object versioning enabled, which is the recovery
  # path for a corrupted or accidentally-deleted state file.
  backend "gcs" {
    bucket = "video-platform-terraform-state"
    prefix = "platform"
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

provider "google-beta" {
  project = var.project_id
  region  = var.region
}

locals {
  common_labels = {
    platform    = "video-platform"
    environment = var.environment
    managed_by  = "terraform"
  }
}

# Enabling APIs in Terraform rather than by hand means a fresh project can be
# stood up from an empty state, which is what makes the disaster-recovery plan
# something other than a document.
resource "google_project_service" "required" {
  for_each = toset([
    "compute.googleapis.com",
    "container.googleapis.com",
    "spanner.googleapis.com",
    "bigtable.googleapis.com",
    "bigtableadmin.googleapis.com",
    "bigquery.googleapis.com",
    "storage.googleapis.com",
    "pubsub.googleapis.com",
    "redis.googleapis.com",
    "transcoder.googleapis.com",
    "livestream.googleapis.com",
    "networkservices.googleapis.com",
    "certificatemanager.googleapis.com",
    "secretmanager.googleapis.com",
    "artifactregistry.googleapis.com",
    "cloudkms.googleapis.com",
    "dataflow.googleapis.com",
    "eventarc.googleapis.com",
    "identitytoolkit.googleapis.com",
    "monitoring.googleapis.com",
    "logging.googleapis.com",
    "cloudtrace.googleapis.com",
  ])

  service = each.value
  # Disabling an API on destroy would take down anything else in the project
  # that happens to use it.
  disable_on_destroy = false
}

module "network" {
  source = "./modules/network"

  project_id  = var.project_id
  region      = var.region
  environment = var.environment
  labels      = local.common_labels

  depends_on = [google_project_service.required]
}

module "gke" {
  source = "./modules/gke"

  project_id     = var.project_id
  region         = var.region
  environment    = var.environment
  network_id     = module.network.network_id
  subnetwork_id  = module.network.subnetwork_id
  pods_range     = module.network.pods_range_name
  services_range = module.network.services_range_name
  labels         = local.common_labels
}

module "storage" {
  source = "./modules/storage"

  project_id  = var.project_id
  region      = var.region
  environment = var.environment
  labels      = local.common_labels

  depends_on = [google_project_service.required]
}

module "spanner" {
  source = "./modules/spanner"

  project_id       = var.project_id
  environment      = var.environment
  instance_config  = var.spanner_instance_config
  processing_units = var.spanner_processing_units
  labels           = local.common_labels

  depends_on = [google_project_service.required]
}

module "bigtable" {
  source = "./modules/bigtable"

  project_id  = var.project_id
  region      = var.region
  environment = var.environment
  labels      = local.common_labels

  depends_on = [google_project_service.required]
}

module "pubsub" {
  source = "./modules/pubsub"

  project_id  = var.project_id
  environment = var.environment
  labels      = local.common_labels

  depends_on = [google_project_service.required]
}

module "cdn" {
  source = "./modules/cdn"

  project_id   = var.project_id
  environment  = var.environment
  media_bucket = module.storage.media_bucket_name
  domain_names = var.domain_names
  gke_neg_name = module.gke.gateway_neg_name
  labels       = local.common_labels

  signing_key_secret_id = module.secrets.secret_ids["video-platform-cdn-signing-key"]
  signing_key_version   = var.cdn_signing_key_version
}

module "registry" {
  source = "./modules/registry"

  project_id  = var.project_id
  region      = var.region
  environment = var.environment
  labels      = local.common_labels

  workload_service_accounts = module.gke.service_account_emails

  depends_on = [google_project_service.required]
}

module "sql" {
  source = "./modules/sql"

  project_id   = var.project_id
  region       = var.region
  environment  = var.environment
  network_id   = module.network.network_id
  tier         = var.sql_tier
  disk_size_gb = var.sql_disk_size_gb
  labels       = local.common_labels

  # The instance draws its private IP from the peering range, so it cannot be
  # created until that peering exists. Terraform sees no dependency between
  # them on its own — the relationship runs through the network, not through
  # an attribute reference.
  depends_on = [module.network]
}

module "redis" {
  source = "./modules/redis"

  project_id     = var.project_id
  region         = var.region
  environment    = var.environment
  network_id     = module.network.network_id
  memory_size_gb = var.redis_memory_size_gb
  labels         = local.common_labels

  depends_on = [module.network]
}

module "bigquery" {
  source = "./modules/bigquery"

  project_id  = var.project_id
  region      = var.region
  environment = var.environment
  labels      = local.common_labels

  depends_on = [google_project_service.required]
}

# The streaming job reads the watch-beacon stream. Granted on the one
# subscription it consumes rather than project-wide: a pipeline that can pull
# from every subscription in the project can drain queues it has no part in.
resource "google_pubsub_subscription_iam_member" "dataflow_watch_events" {
  project      = var.project_id
  subscription = module.pubsub.subscription_ids["engagement-view-sub"]
  role         = "roles/pubsub.subscriber"
  member       = "serviceAccount:${module.bigquery.dataflow_service_account}"
}

module "secrets" {
  source = "./modules/secrets"

  project_id  = var.project_id
  environment = var.environment
  labels      = local.common_labels

  database_urls      = module.sql.database_urls
  video_readonly_url = module.sql.video_readonly_url
  redis_url          = module.redis.redis_url

  # Least privilege, per secret. Each entry answers "which pods can read this
  # exact value", and anything absent from this map is readable by nothing.
  accessors = {
    "video-platform-db-identity-url"       = [module.gke.service_account_emails["identity-service"]]
    "video-platform-db-video-url"          = [module.gke.service_account_emails["video-service"]]
    "video-platform-db-upload-url"         = [module.gke.service_account_emails["upload-service"]]
    "video-platform-db-transcode-url"      = [module.gke.service_account_emails["transcode-service"]]
    "video-platform-db-engagement-url"     = [module.gke.service_account_emails["engagement-service"]]
    "video-platform-db-video-readonly-url" = [module.gke.service_account_emails["search-service"]]

    "video-platform-redis-url" = [
      module.gke.service_account_emails["api-gateway"],
      module.gke.service_account_emails["identity-service"],
      module.gke.service_account_emails["video-service"],
      module.gke.service_account_emails["feed-service"],
      module.gke.service_account_emails["notification-service"],
    ]

    # Only the issuer holds the private half. Everything else verifies against
    # the public key, which is what makes token forgery require compromising
    # identity-service specifically rather than any pod in the mesh.
    "video-platform-signing-key-private-pem" = [module.gke.service_account_emails["identity-service"]]
    "video-platform-signing-key-public-pem" = [
      module.gke.service_account_emails["identity-service"],
      module.gke.service_account_emails["api-gateway"],
    ]

    "video-platform-cdn-signing-key" = [module.gke.service_account_emails["video-service"]]
  }
}
