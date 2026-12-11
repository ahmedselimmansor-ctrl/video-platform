variable "project_id" { type = string }
variable "region" { type = string }
variable "environment" { type = string }
variable "labels" { type = map(string) }

resource "google_compute_network" "main" {
  name    = "video-platform-${var.environment}"
  project = var.project_id

  # Custom subnets, not auto: auto mode creates a subnet in every region with
  # fixed ranges, which wastes address space and makes future peering harder.
  auto_create_subnetworks = false
  routing_mode            = "GLOBAL"
}

resource "google_compute_subnetwork" "main" {
  name    = "video-platform-${var.environment}-${var.region}"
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
  name    = "video-platform-${var.environment}-router"
  project = var.project_id
  region  = var.region
  network = google_compute_network.main.id
}

resource "google_compute_router_nat" "main" {
  name    = "video-platform-${var.environment}-nat"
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

/**
 * Private service access.
 *
 * Cloud SQL and Memorystore do not live in this VPC; they live in a Google-run
 * producer network that is peered to it. That peering needs a block of our
 * address space reserved for it up front, because the managed instances draw
 * their private IPs from this range. Without it neither service can be created
 * with a private IP at all, and the only alternative Cloud SQL offers is a
 * public endpoint.
 *
 * The /16 is deliberately generous and deliberately outside the subnet and
 * secondary ranges above: the peering range cannot overlap anything already
 * routed, and growing it later means recreating the peering, which means
 * recreating every instance drawing from it.
 */
resource "google_compute_global_address" "private_service_access" {
  project       = var.project_id
  name          = "video-platform-${var.environment}-psa"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  address       = "10.90.0.0"
  prefix_length = 16
  network       = google_compute_network.main.id
}

resource "google_service_networking_connection" "private_service_access" {
  network                 = google_compute_network.main.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.private_service_access.name]

  # Without this, `terraform destroy` leaves an orphaned peering that blocks
  # the network from being deleted and has to be cleaned up by hand.
  deletion_policy = "ABANDON"
}

# Default-deny egress, with an explicit allowlist. A compromised pod should not
# be able to reach an arbitrary host on the internet.
resource "google_compute_firewall" "deny_egress_default" {
  name      = "video-platform-${var.environment}-deny-egress"
  project   = var.project_id
  network   = google_compute_network.main.name
  direction = "EGRESS"
  priority  = 65000

  deny { protocol = "all" }

  destination_ranges = ["0.0.0.0/0"]
}

resource "google_compute_firewall" "allow_egress_google" {
  name      = "video-platform-${var.environment}-allow-egress-google"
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

# Postgres and Redis. The allowlist above stops at 443, so without this rule
# every database connection is dropped by the default-deny — the managed
# instances would be reachable by route and unreachable by policy, which
# presents as a connection timeout rather than anything that names a firewall.
resource "google_compute_firewall" "allow_egress_data_tier" {
  name      = "video-platform-${var.environment}-allow-egress-data"
  project   = var.project_id
  network   = google_compute_network.main.name
  direction = "EGRESS"
  priority  = 1000

  allow {
    protocol = "tcp"
    ports    = ["5432", "6379"]
  }

  # Scoped to the peering range, not to 10.0.0.0/8: this opens a database port,
  # and it should open it towards the managed instances only.
  destination_ranges = [
    "${google_compute_global_address.private_service_access.address}/${google_compute_global_address.private_service_access.prefix_length}",
  ]
}

output "private_service_range" {
  description = "CIDR the managed data tier draws its private IPs from."
  value       = "${google_compute_global_address.private_service_access.address}/${google_compute_global_address.private_service_access.prefix_length}"
}

output "private_service_connection" {
  description = "Depend on this so instances are not created before the peering exists."
  value       = google_service_networking_connection.private_service_access.id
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
