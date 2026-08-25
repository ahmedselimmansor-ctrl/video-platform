variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }

resource "google_compute_network" "main" {
  name    = "shany-${var.environment}"
  project = var.project_id

  # Custom subnets, not auto: auto mode creates a subnet in every region with
  # fixed ranges, which wastes address space and makes future peering harder.
  auto_create_subnetworks = false
  routing_mode            = "GLOBAL"
}

resource "google_compute_subnetwork" "main" {
  name    = "shany-${var.environment}-${var.region}"
  project = var.project_id
  region  = var.region
  network = google_compute_network.main.id

  ip_cidr_range = "10.0.0.0/20"

  # Secondary ranges for VPC-native GKE. Pods get real routable addresses, so
  # the load balancer can target them directly through a NEG instead of going
  # through kube-proxy on a node.
  secondary_ip_range {
    range_name    = "pods"
    ip_cidr_range = "10.4.0.0/14" # ~260k pod addresses
  }

  secondary_ip_range {
    range_name    = "services"
    ip_cidr_range = "10.8.0.0/20"
  }

  # Flow logs are the only way to answer "what talked to what" after an
  # incident. Sampled at 50% to keep the cost proportionate.
  log_config {
    aggregation_interval = "INTERVAL_5_SEC"
    flow_sampling        = 0.5
    metadata             = "INCLUDE_ALL_METADATA"
  }

  private_ip_google_access = true
}

/**
 * Cloud NAT.
 *
 * Private nodes have no external IP, so egress to the internet (package
 * registries, webhooks, OAuth providers) needs NAT. Without it, a private
 * cluster cannot pull an image from anywhere outside Artifact Registry.
 */
resource "google_compute_router" "main" {
  name    = "shany-${var.environment}-router"
  project = var.project_id
  region  = var.region
  network = google_compute_network.main.id
}

resource "google_compute_router_nat" "main" {
  name    = "shany-${var.environment}-nat"
  project = var.project_id
  region  = var.region
  router  = google_compute_router.main.name

  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"

  log_config {
    enable = true
    # Errors only: logging every translation is enormous and almost never what
    # you want to read.
    filter = "ERRORS_ONLY"
  }

  # More ports per VM than the default 64. Services that fan out to many
  # destinations exhaust the default allocation and start failing connections
  # with no obvious cause.
  min_ports_per_vm = 256
}

# Default-deny egress, with an explicit allowlist. A compromised pod should not
# be able to reach an arbitrary host on the internet.
resource "google_compute_firewall" "deny_egress_default" {
  name      = "shany-${var.environment}-deny-egress"
  project   = var.project_id
  network   = google_compute_network.main.name
  direction = "EGRESS"
  priority  = 65000

  deny { protocol = "all" }

  destination_ranges = ["0.0.0.0/0"]
}

resource "google_compute_firewall" "allow_egress_google" {
  name      = "shany-${var.environment}-allow-egress-google"
  project   = var.project_id
  network   = google_compute_network.main.name
  direction = "EGRESS"
  priority  = 1000

  allow {
    protocol = "tcp"
    ports    = ["443", "80"]
  }

  # Google APIs via Private Google Access, plus in-VPC traffic.
  destination_ranges = [
    "199.36.153.8/30", # private.googleapis.com
    "10.0.0.0/8",
  ]
}

output "network_id" {
  value = google_compute_network.main.id
}

output "subnetwork_id" {
  value = google_compute_subnetwork.main.id
}

output "pods_range_name" {
  value = "pods"
}

output "services_range_name" {
  value = "services"
}
