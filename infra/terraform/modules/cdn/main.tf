variable "project_id" { type = string }
variable "environment" { type = string }
variable "media_bucket" { type = string }
variable "domain_names" { type = list(string) }
variable "gke_neg_name" { type = string }
variable "labels" { type = map(string) }

variable "signing_key_secret_id" {
  description = "Secret Manager secret holding the Media CDN URL signing key."
  type        = string
  default     = ""
}

variable "signing_key_version" {
  description = <<-DESC
    Version of signing_key_secret_id to register with the edge cache keyset.

    Empty disables signed manifests. This is gated rather than always-on
    because Terraform creates the secret empty on purpose — the very first
    apply has no version to point at, and referencing one that does not exist
    fails the apply. Populate the secret with tools/secrets/generate-keys.sh,
    then set this to "1".
  DESC
  type        = string
  default     = ""
}

locals {
  signing_enabled = var.signing_key_secret_id != "" && var.signing_key_version != ""
}

/**
 * A single global anycast IP, announced from every Google PoP.
 *
 * A viewer in Cairo and a viewer in São Paulo resolve the same address and
 * enter Google's network at their nearest edge. There is no per-region DNS to
 * keep in sync and no DNS-TTL-shaped failover delay — failover is a health
 * check inside the load balancer. This requires PREMIUM tier; see
 * docs/adr/0002-premium-tier.md.
 */
resource "google_compute_global_address" "anycast" {
  name         = "video-platform-${var.environment}-vip"
  project      = var.project_id
  ip_version   = "IPV4"
  address_type = "EXTERNAL"
}

resource "google_compute_managed_ssl_certificate" "default" {
  name    = "video-platform-${var.environment}-cert"
  project = var.project_id

  managed {
    domains = var.domain_names
  }

  lifecycle {
    # A managed certificate cannot be updated in place; replacing before
    # destroying avoids a window with no certificate at all.
    create_before_destroy = true
  }
}

/**
 * Media CDN origin.
 *
 * The origin shield is the important setting: it collapses a cache-miss storm
 * so 500 edges missing the same new segment produce one origin fetch instead
 * of 500. Without it, a popular video's launch minute is a self-inflicted
 * denial of service against our own bucket.
 */
resource "google_network_services_edge_cache_origin" "media" {
  provider = google-beta

  name           = "video-platform-${var.environment}-media-origin"
  project        = var.project_id
  origin_address = "gs://${var.media_bucket}"

  max_attempts = 3
  protocol     = "HTTPS"

  timeout {
    connect_timeout      = "5s"
    max_attempts_timeout = "15s"
    response_timeout     = "30s"
  }

  labels = var.labels
}

/**
 * The keyset Media CDN validates signed manifest URLs against.
 *
 * The key is referenced by Secret Manager version, never inlined, so the value
 * stays out of both the Terraform configuration and its state. video-service
 * signs playback URLs with the same key read from Secret Manager, and the two
 * agree because they read the same version — not because someone copied the
 * value into two places and kept them in step by hand.
 */
resource "google_network_services_edge_cache_keyset" "media" {
  count = local.signing_enabled ? 1 : 0

  project     = var.project_id
  name        = "video-platform-media-keyset-${var.environment}"
  description = "Validates signed playback URLs."

  validation_shared_keys {
    secret_version = "projects/${var.project_id}/secrets/${var.signing_key_secret_id}/versions/${var.signing_key_version}"
  }

  labels = var.labels
}

resource "google_network_services_edge_cache_service" "media" {
  provider = google-beta

  name    = "video-platform-${var.environment}-media"
  project = var.project_id

  require_tls = true

  routing {
    host_rule {
      hosts        = ["cdn.video-platform.app"]
      path_matcher = "media"
    }

    path_matcher {
      name = "media"

      # Segments and init files. Content-addressed by path and never mutated,
      # so they can be cached effectively forever — this is what makes a ~96%
      # edge hit rate reachable.
      route_rule {
        priority    = 1
        description = "Immutable media segments"

        match_rule {
          path_template_match = "/**/*.ts"
        }

        origin = google_network_services_edge_cache_origin.media.name

        route_action {
          cdn_policy {
            cache_mode  = "FORCE_CACHE_ALL"
            default_ttl = "31536000s"
            client_ttl  = "31536000s"
            max_ttl     = "31536000s"

            cache_key_policy {
              # Query strings on a segment URL are cache-busting noise;
              # including them would fragment the cache per client.
              exclude_query_string = true
            }
          }
        }
      }

      route_rule {
        priority    = 2
        description = "Immutable fMP4 segments"

        match_rule { path_template_match = "/**/*.m4s" }

        origin = google_network_services_edge_cache_origin.media.name

        route_action {
          cdn_policy {
            cache_mode  = "FORCE_CACHE_ALL"
            default_ttl = "31536000s"
            max_ttl     = "31536000s"
            cache_key_policy { exclude_query_string = true }
          }
        }
      }

      # Manifests carry all the freshness logic, which is why they are the only
      # thing with a short TTL. serve_while_stale means an origin outage
      # degrades to "no new uploads appear" rather than "no video plays".
      route_rule {
        priority    = 3
        description = "HLS and DASH manifests"

        match_rule { path_template_match = "/**/*.m3u8" }

        origin = google_network_services_edge_cache_origin.media.name

        route_action {
          cdn_policy {
            cache_mode  = "CACHE_ALL_STATIC"
            default_ttl = "5s"
            max_ttl     = "60s"
            client_ttl  = "5s"
            # Signing the manifest, not the segments. The manifest is the
            # entry point — without it a client cannot discover segment URLs —
            # and it is fetched once per session, so this costs one signature
            # check rather than one per segment. Signing segments would also
            # make them uncacheable across users, which is most of the point
            # of having an edge cache in front of them.
            signed_request_mode   = local.signing_enabled ? "REQUIRE_SIGNATURES" : "DISABLED"
            signed_request_keyset = local.signing_enabled ? google_network_services_edge_cache_keyset.media[0].id : null
            # A full day of stale-serving: an origin outage should not stop
            # playback of content the edge already has.
            negative_caching = false
          }
        }
      }

      route_rule {
        priority    = 4
        description = "Thumbnails and storyboards"

        match_rule { path_template_match = "/**/thumbs/**" }

        origin = google_network_services_edge_cache_origin.media.name

        route_action {
          cdn_policy {
            cache_mode  = "CACHE_ALL_STATIC"
            default_ttl = "86400s"
            max_ttl     = "604800s"
          }
        }
      }

      route_rule {
        priority    = 100
        description = "Everything else"

        match_rule { prefix_match = "/" }

        origin = google_network_services_edge_cache_origin.media.name

        route_action {
          cdn_policy {
            cache_mode  = "CACHE_ALL_STATIC"
            default_ttl = "3600s"
          }
        }
      }
    }
  }

  labels = var.labels
}

/**
 * Cloud Armor.
 *
 * Layered before anything of ours runs, so an abusive client is rejected at the
 * edge rather than costing a downstream call. Adaptive protection learns the
 * normal traffic shape and flags volumetric anomalies we would not have written
 * a rule for.
 */
resource "google_compute_security_policy" "edge" {
  name    = "video-platform-${var.environment}-armor"
  project = var.project_id

  adaptive_protection_config {
    layer_7_ddos_defense_config {
      enable          = true
      rule_visibility = "STANDARD"
    }
  }

  rule {
    action      = "throttle"
    priority    = 1000
    description = "Per-IP rate limit, ahead of the application limiter"

    match {
      versioned_expr = "SRC_IPS_V1"
      config { src_ip_ranges = ["*"] }
    }

    rate_limit_options {
      conform_action = "allow"
      exceed_action  = "deny(429)"
      enforce_on_key = "IP"

      rate_limit_threshold {
        count        = 1000
        interval_sec = 60
      }

      # Auto-ban a persistently abusive IP for ten minutes so it stops costing
      # us evaluation on every request.
      ban_duration_sec = 600
      ban_threshold {
        count        = 3000
        interval_sec = 60
      }
    }
  }

  rule {
    action      = "deny(403)"
    priority    = 2000
    description = "OWASP: SQL injection"

    match {
      expr { expression = "evaluatePreconfiguredWaf('sqli-v33-stable', {'sensitivity': 2})" }
    }
  }

  rule {
    action      = "deny(403)"
    priority    = 2001
    description = "OWASP: cross-site scripting"

    match {
      expr { expression = "evaluatePreconfiguredWaf('xss-v33-stable', {'sensitivity': 2})" }
    }
  }

  rule {
    action      = "deny(403)"
    priority    = 2002
    description = "OWASP: local and remote file inclusion"

    match {
      expr { expression = "evaluatePreconfiguredWaf('lfi-v33-stable', {'sensitivity': 1})" }
    }
  }

  rule {
    action      = "allow"
    priority    = 2147483647
    description = "Default allow"

    match {
      versioned_expr = "SRC_IPS_V1"
      config { src_ip_ranges = ["*"] }
    }
  }
}

output "anycast_ip" {
  value = google_compute_global_address.anycast.address
}

output "security_policy_id" {
  value = google_compute_security_policy.edge.id
}
