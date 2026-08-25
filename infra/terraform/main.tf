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
    bucket = "shany-terraform-state"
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
    platform    = "shany"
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
}
