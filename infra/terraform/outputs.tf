# Root outputs: the handful of values you need in hand to point DNS at the
# platform, connect to the data tier, or push an image. Anything not here is an
# implementation detail of a module.

output "cluster_name" {
  description = "For `gcloud container clusters get-credentials`."
  value       = module.gke.cluster_name
}

output "cdn_anycast_ip" {
  description = "Point the apex and media A records here."
  value       = module.cdn.anycast_ip
}

output "artifact_registry" {
  description = "Registry `make push` targets."
  value       = module.registry.repository_url
}

output "sql_connection_name" {
  description = "For the Cloud SQL proxy and admin access."
  value       = module.sql.connection_name
}

output "redis_host" {
  value = module.redis.host
}

output "analytics_table" {
  description = "Fully-qualified watch_events table for the Dataflow sink."
  value       = module.bigquery.watch_events_table
}

output "secrets_needing_values" {
  description = <<-DESC
    Secrets Terraform created but deliberately did not populate. Each needs a
    version added out of band before the first deploy, or the pods that read
    them will start and fail on their first request rather than at boot.
  DESC
  value       = module.secrets.externally_supplied
}

output "dataflow_service_account" {
  description = "Identity the streaming pipeline runs as."
  value       = module.bigquery.dataflow_service_account
}

output "dataflow_bucket" {
  description = "Staging and temp location for pipeline launches."
  value       = module.bigquery.dataflow_bucket
}
