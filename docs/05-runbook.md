# Runbook

## SLOs

| SLI | Target | Window | Error budget |
|---|---|---|---|
| Watch-page availability | 99.95% | 28 d | 20 min |
| Watch-page latency | p95 < 300 ms | 28 d | — |
| Video startup time | p95 < 1.5 s | 28 d | — |
| Rebuffer ratio | < 0.5% | 28 d | — |
| Upload success rate | > 99.0% | 28 d | — |
| Transcode completion | > 99.5% within 10× realtime | 28 d | — |
| API availability (all) | 99.9% | 28 d | 40 min |

**Error-budget policy.** Budget exhausted → feature releases stop, reliability work takes
priority until the trailing window recovers. Budget above 50% remaining → ship freely.
This is a written agreement, not a suggestion; it is what keeps "move fast" and "stay up"
from being renegotiated during every incident.

---

## Alerts

Alerts page a human only if a human must act now. Everything else is a ticket.

| Alert | Condition | Severity |
|---|---|---|
| `WatchPathDown` | Availability < 99% for 5 min | **Page** |
| `WatchLatencyHigh` | p95 > 800 ms for 10 min | **Page** |
| `CDNHitRateLow` | < 90% for 10 min | **Page** (origin is about to melt) |
| `PubSubBacklogGrowing` | `num_undelivered` > 100 k and rising 15 min | **Page** |
| `SpannerCPUHigh` | > 80% high-priority for 10 min | **Page** |
| `DLQNonEmpty` | Any DLQ > 0 for 15 min | Ticket |
| `TranscodeSlow` | p95 > 120 s per video-minute | Ticket |
| `UploadFailureRate` | > 3% for 10 min | Ticket |
| `CertExpiry` | < 14 days | Ticket |
| `ErrorBudgetBurn` | 2% of 28-day budget in 1 h | **Page** |

---

## Common incidents

### CDN hit rate collapses

**Symptom:** origin egress spikes, GCS latency rises, startup time degrades.

**Usual causes, in order of likelihood:**
1. A deploy changed segment URLs (e.g. a new `ladder_version`), invalidating the whole cache.
2. `Cache-Control` regressed on newly written objects.
3. A cache invalidation was issued too broadly.
4. Genuine traffic shift to cold content.

**Actions:**
```bash
# What is actually being served, and with what headers?
gcloud logging read 'resource.type="http_load_balancer" AND httpRequest.status=200' \
  --limit=50 --format='value(httpRequest.requestUrl, jsonPayload.cacheHit)'

# Confirm headers on a sample segment
curl -sI "https://cdn.video-platform.app/<video_id>/hls/720p/seg-00000.ts" | grep -i cache
```
If headers regressed, fix and **backfill** with a metadata-only rewrite over affected
objects. Do not wait for natural expiry — segments are cached for a year.

### Pub/Sub backlog growing

**Check first:** is it the producer spiking or the consumer stalling?

```bash
gcloud monitoring time-series list \
  --filter='metric.type="pubsub.googleapis.com/subscription/num_undelivered_messages"'
kubectl top pods -l app=transcode-service
kubectl logs -l app=transcode-service --tail=200 | grep -i 'nack\|deadline\|error'
```

| Finding | Action |
|---|---|
| Consumers CPU-saturated | HPA should already be scaling; check `maxReplicas` isn't the ceiling |
| Consumers idle but backlog grows | Downstream dependency is slow — check Spanner/Bigtable latency |
| Same messages redelivering | A poison message is looping; check the DLQ and the ack deadline |
| Producer spike | Legitimate load — verify autoscaling headroom, consider shedding non-essential events |

Backlog is a *symptom*. Scaling consumers when the real problem is a slow database makes it
worse by adding connections.

### Spanner CPU high

```bash
gcloud spanner databases execute-sql video-platform-db --instance=video-platform \
  --sql="SELECT text, execution_count, avg_latency_seconds
         FROM SPANNER_SYS.QUERY_STATS_TOP_MINUTE
         ORDER BY avg_latency_seconds * execution_count DESC LIMIT 10"

gcloud spanner databases execute-sql video-platform-db --instance=video-platform \
  --sql="SELECT * FROM SPANNER_SYS.LOCK_STATS_TOP_MINUTE ORDER BY
         total_lock_wait_seconds DESC LIMIT 10"
```

Look for: a missing index causing a full scan, a hotspot (one key range dominating), or
lock contention from a transaction holding rows too long. Immediate mitigation is to add
nodes; the fix is almost always the query or the key design.

### Video stuck in `processing`

```bash
# Where did it stop?
gcloud transcoder jobs list --location=us-central1 --filter="labels.video_id=<id>"
kubectl logs -l app=transcode-service | grep <video_id>
gcloud pubsub subscriptions pull video-uploaded-dlq --limit=10 --auto-ack=false
```

| Cause | Fix |
|---|---|
| Transcoder job failed (bad codec/corrupt source) | Mark `status=failed`, notify the creator with the specific reason |
| Event never arrived | Check the Eventarc trigger; replay from the DLQ or re-emit manually |
| Job succeeded, publish event lost | Re-publish `video.transcoded` — every consumer is idempotent |

```bash
# Look first. -inspect prints what is waiting without consuming or acking it,
# so a wrong guess about the cause costs nothing.
go run ./tools/dlq-replay -project "$PROJECT_ID" -topic video.transcoded -inspect

# Replay one video, once the fix is deployed. -filter matches a substring of
# the payload, so the video ID selects that video's messages.
go run ./tools/dlq-replay -project "$PROJECT_ID" -topic video.transcoded -filter <video_id>

# Replay everything on the topic.
go run ./tools/dlq-replay -project "$PROJECT_ID" -topic video.transcoded
```

Replaying is safe: every consumer dedupes — video-service on
`(video_id, ladder_version)`, feed-service and notification-service on the
event ID. A message sitting in a DLQ is a bug rather than a retry, though, so
replaying before the cause is fixed just refills the DLQ.

### Rate limiter rejecting valid traffic

Check whether Redis is healthy before touching limits — a failed Redis read must **fail
open**, and a limiter that fails closed turns a cache blip into a full outage.

```bash
kubectl exec -it deploy/api-gateway -- redis-cli -h $REDIS_HOST info stats
kubectl logs -l app=api-gateway | grep -c 'rate_limit_fail_open'
```

Verified in `services/api-gateway/src/common/rate-limit/token-bucket.spec.ts`.

---

## Provisioning a new environment

The order matters, and not for the usual reason. Terraform creates three
secrets — the JWT signing keypair and the Media CDN signing key — as empty
containers on purpose: putting a token-minting key into a Terraform variable
writes it to the state file, which is a GCS object with a far wider read
audience than that key should ever have. So the first apply cannot know the
CDN key, and anything that references it has to come later. That is what makes
this two passes rather than one.

```bash
export PROJECT_ID=video-platform-prod ENVIRONMENT=prod

# 1. Everything that does not depend on a secret value. The CDN keyset is
#    skipped on this pass because cdn_signing_key_version defaults to empty.
make tf-apply

# 2. Generate the key material and upload it. Nothing is written to disk.
make secrets-keygen

# 3. Re-apply, now registering the CDN keyset against version 1. Playback
#    manifests move from unsigned to REQUIRE_SIGNATURES here.
(cd infra/terraform && terraform apply -var 'cdn_signing_key_version=1')

# 4. Bridge Secret Manager into the Kubernetes Secrets the manifests read.
#    Dry-run first: it verifies every source exists and is non-empty without
#    touching the cluster.
make secrets-check
make secrets-sync

# 5. Schema, then workloads.
make migrate
make k8s-apply
```

### Why step 4 exists

The manifests reference `video-platform-db`, `video-platform-redis`, `video-platform-signing-key`, and
`video-platform-cdn`. Those are Kubernetes Secrets; Terraform manages Secret Manager.
`make secrets-sync` is the bridge. It refuses to apply anything if any source
is missing or has no enabled version, because a partially-populated Secret is
worse than an absent one — the pods start, come up against a key that exists
but is empty, and fail somewhere far from the cause.

Values move from `gcloud` to `kubectl` over FIFOs in a private directory. They
are never written to disk and never appear as command arguments, where any
process on the host could read them out of `/proc`.

### Rotation

Secrets do not reach running pods on their own:

```bash
FORCE=true make secrets-keygen   # mint new key material
make secrets-sync                # update the Kubernetes Secrets
kubectl rollout restart deployment -n video-platform
```

Rotating the signing key invalidates every access token issued under it.
Refresh tokens survive, so clients recover on their next refresh rather than
being logged out — but they recover over the refresh window, not instantly.
Rotating during peak means that entire window's worth of refreshes lands at
once on identity-service.

Rotating the CDN key needs the keyset to carry both versions for at least as
long as the longest signed URL TTL, or in-flight playback sessions start
getting 403s from the edge mid-stream.

## Deploys

### Normal rollout

```bash
make build IMAGE_TAG=$(git rev-parse --short HEAD)
make push  IMAGE_TAG=$(git rev-parse --short HEAD)
kubectl apply -k infra/k8s/overlays/prod
kubectl rollout status deploy/<service> --timeout=5m
```

Canary: 5% for 10 min → 25% for 10 min → 100%, with automatic rollback if the canary's
error rate exceeds baseline by 2× or p95 latency by 1.5×.

### Rollback

```bash
kubectl rollout undo deploy/<service>
```

**Database migrations are the exception** — they must be backward compatible for at least
one release, because a rollback of the app cannot roll back the schema:

1. Release N: add the column/table, write to both old and new, read old.
2. Release N+1: read new.
3. Release N+2: stop writing old.
4. Release N+3: drop old.

Never combine a schema change and a read-path change in the same release.

### Breaking a proto contract

Don't. If unavoidable: new package version → deploy the server supporting both → migrate
callers one at a time → remove the old version after every caller is confirmed off it
(check the per-version RPC metric, don't assume).

---

## Capacity

Review monthly against:

| Resource | Signal | Headroom target |
|---|---|---|
| GKE | Node autoscaler at max for > 5 min | 30% |
| Spanner | Sustained CPU > 55% | 45% |
| Bigtable | Sustained CPU > 60% | 40% |
| Memorystore | Memory > 70%, evictions > 0 | 30% |
| Transcoder | Concurrent jobs vs. quota | 50% |

Peak is Friday–Sunday 18:00–23:00 local time in the largest market. Provision for
**peak + 40%**, not for the average — the whole point of the CDN and the async pipeline is
that the origin tier never has to be sized for peak *viewing*, only for peak *interaction*.

---

## On-call checklist

1. Acknowledge the page.
2. Check the [status dashboard](https://console.cloud.google.com/monitoring/dashboards) — is it one service or everything?
3. Check recent deploys: `kubectl rollout history deploy/<service>`. Most incidents are a deploy.
4. If a recent deploy correlates → roll back first, investigate after.
5. Mitigate before diagnosing. Restoring service is the goal; root cause is the follow-up.
6. Post an incident note in `#video-platform-incidents` with impact, current state, and next update time.
7. Blameless postmortem within 48 h for anything that consumed > 10% of an error budget.
