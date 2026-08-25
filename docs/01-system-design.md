# System design

The rationale behind the numbers. Every claim here maps to a configuration value in
`infra/` or a constant in a service.

---

## Latency and throughput

### Budget

We spend a **200 ms p99 budget for the watch page metadata call**, allocated as:

| Hop | p50 | p99 | Notes |
|---|---|---|---|
| Client → edge (anycast) | 15 ms | 60 ms | Geography; not ours to fix |
| Edge → gateway (Google backbone) | 5 ms | 20 ms | Premium Tier private fibre |
| Gateway auth (Redis hit) | 0.4 ms | 2 ms | JWT verified locally; only revocation hits Redis |
| Gateway → video-service (gRPC) | 3 ms | 12 ms | Same cluster, HTTP/2, no TLS handshake per call |
| video-service → Redis (hit, 94%) | 0.5 ms | 3 ms | |
| video-service → Spanner (miss) | 6 ms | 45 ms | Same-region read, bounded staleness |
| Serialization + gateway assembly | 2 ms | 8 ms | Protobuf, not JSON, between services |
| **Total** | **~30 ms** | **~150 ms** | 50 ms headroom |

Video **start time** is a separate budget: 1.5 s to first frame at p95. That is dominated
by manifest fetch + first segment fetch, both from Media CDN, which is why the first
segment of the lowest rendition is deliberately short (2 s) and pre-warmed.

### Throughput

Design point: **1 M concurrent viewers, 50 k RPS metadata, 500 k view-beacons/sec peak.**

- Beacons are batched client-side (10 s window) and delivered over one Pub/Sub publish per batch, so 500 k events/sec ≈ 50 k publishes/sec.
- Bigtable absorbs increments at ~10 k QPS per node; the counter table is provisioned for 60 nodes with room to autoscale.
- Video bytes are ~3.5 Tbps at that concurrency and are served *entirely* by Media CDN. Origin egress is the cache-miss rate (~4%) plus transcode reads.

### What we do to protect the tail

1. **Hedged requests.** For idempotent reads, the gateway fires a second request at p95 latency and takes the first response. Costs ~5% extra RPS, cuts p99 by ~40%.
2. **Deadline propagation.** The client deadline travels in gRPC metadata; every downstream call derives its deadline from the remaining budget. Nothing works on a request whose answer is already too late.
3. **No unbounded fan-out on the read path.** The watch page makes exactly three downstream calls, in parallel.
4. **Connection reuse everywhere.** gRPC channels are long-lived; the LB uses HTTP/2 to backends; Redis and Spanner use pooled sessions.

---

## Availability and durability

| Component | Target | Mechanism |
|---|---|---|
| Watch path | 99.99% | Multi-region LB, ≥3 zones, CDN absorbs origin outages |
| Upload path | 99.9% | Resumable uploads survive our downtime entirely — the client retries the GCS URL |
| Metadata durability | 99.999999999% | Spanner synchronous replication across ≥3 zones |
| Media durability | 99.999999999% | GCS multi-region, erasure-coded across regions |
| Analytics | 99.5% | Best-effort; BigQuery loss is recoverable from Pub/Sub retention |

**Availability is a product decision, not just an infra one.** A 99.99% watch path means
52 minutes of downtime per year. We buy most of that back by making the CDN able to serve
video when the origin is entirely gone: manifests carry a 5 s TTL but Media CDN is
configured with `serve_while_stale = 86400`, so an origin outage degrades to "no new
uploads appear" rather than "no video plays".

Durability of an *in-flight upload* is the interesting case. Between the client's last byte
and the transcode job's completion, the only copy is the GCS staging object. We therefore:

- Never delete the staging object until the transcoded renditions are verified.
- Write the upload session row to Spanner **before** minting the signed URL, so a crashed upload is discoverable and resumable.
- Set a 7-day lifecycle rule on the staging bucket, not 1 day, to survive a long transcode backlog.

---

## CAP and PACELC

CAP is the wrong lens for a system like this because different subsystems make different
choices. PACELC is the right one: **if Partitioned, choose A or C; Else, choose L or C.**

| Subsystem | Store | PACELC | Reasoning |
|---|---|---|---|
| Accounts, video ownership, monetization | Spanner | **PC/EC** | A double-spend or a lost ownership record is unrecoverable. We accept ~10 ms of extra latency for TrueTime-backed external consistency, and we accept unavailability during a partition rather than divergence. |
| Video metadata reads (title, description) | Spanner + Redis | **PA/EL** | Served from cache with bounded staleness (`max_staleness = 10s`). A viewer seeing a 10-second-old title is a non-event. |
| View counts, like counts | Bigtable | **PA/EL** | Counters converge. We show approximate values above 1000 anyway ("1.2M views"), so eventual consistency is invisible. |
| Feeds and recommendations | Bigtable + Redis | **PA/EL** | A feed is a *suggestion*. Stale is fine; slow is not. |
| Comments | Postgres | **PC/EC** | Within a region, strongly consistent — a user must see their own comment immediately (read-your-writes). |

### The read-your-writes exception

Eventual consistency is invisible to *other* users but obvious to the *author*. So every
write path returns a **write token** (Spanner commit timestamp or a Bigtable cell version),
which the client echoes on subsequent reads. The service uses it to pick a read mode:

```
read(token) → if token is set and newer than cache entry:
                 bypass cache, do a strong read at ≥ token
              else:
                 serve from cache / bounded-staleness read
```

This gives read-your-writes for the one user who needs it, at the cost of one uncached read,
without forcing strong consistency on the other million viewers. Implemented in
`services/video-service` (`ConsistencyToken`) and `services/engagement-service/internal/consistency`.

---

## Partitioning, replication, sharding

### Spanner

Spanner shards automatically by primary-key range, so **key design is shard design**.

The failure mode to avoid is a hotspot: a monotonically increasing key (timestamp,
auto-increment ID) sends every write to the last split. We therefore:

- Use **UUIDv4 / ULID-with-shuffled-prefix** for `video_id`, `user_id`. Random prefix ⇒ writes spread across all splits.
- Interleave child tables under parents (`VideoStats` under `Videos`) so a video and its stats live in the same split — a join becomes a single-split read.
- For any table that *must* be time-ordered, prefix the key with a **shard bucket**: `PRIMARY KEY (shard_id, event_time, event_id)` where `shard_id = hash(entity) % 64`. Reads fan out over 64 ranges instead of hammering one.

```sql
-- Hotspot: every insert lands on the last split
PRIMARY KEY (created_at, video_id)

-- Spread: 64 concurrent write ranges, still time-ordered within a shard
PRIMARY KEY (shard_id, created_at, video_id)
```

### Bigtable

Bigtable is a sorted map of `row key → columns`; the row key is the *only* index, so it
encodes the query.

| Table | Row key | Query it serves |
|---|---|---|
| `video_counters` | `{video_id_reversed}#{metric}` | Read all counters for a video |
| `watch_history` | `{user_id}#{reverse_ts}` | "My history", newest first, one range scan |
| `user_feed` | `{user_id}#{reverse_ts}#{video_id}` | Home timeline page, one range scan |
| `video_views_ts` | `{shard}#{video_id}#{reverse_ts}` | Per-video view time series for the creator dashboard |

Two idioms carry most of the weight:

- **Reversed IDs as prefixes.** `video_id` reversed distributes sequentially-allocated IDs across the key space, preventing a tablet hotspot.
- **Reverse timestamps** (`Long.MAX_VALUE - ts`). Bigtable scans ascending; storing the complement makes "newest first" a plain forward scan with a `limit`, no sort.

### Replication

- **Spanner:** multi-region `nam-eur-asia1`, one leader region + read-only replicas. Writes pay a cross-region Paxos round-trip (~50-100 ms); reads are local.
- **Bigtable:** two clusters, different regions, `MULTI_CLUSTER_ROUTING` for reads (automatic failover) and single-cluster routing for counter writes (avoids the increment conflict — Bigtable replication is last-write-wins per cell, which is wrong for `ReadModifyWrite`).
- **GCS:** multi-region bucket; Google handles cross-region erasure coding.
- **Redis:** per-region, no cross-region replication. It is a cache; a region losing its cache costs latency, not correctness.

---

## Queues, event-driven design, backpressure

### Topics

| Topic | Producer | Consumers | Ordering | Retention |
|---|---|---|---|---|
| `video.uploaded` | Eventarc (GCS finalize) | transcode-service | none | 7 d |
| `video.transcoded` | transcode-service | video-service, notification | key: `video_id` | 7 d |
| `video.published` | video-service | feed-service | key: `video_id` | 7 d |
| `transcoder.events` | Transcoder API service agent | transcode-service | none | 7 d |
| `engagement.view` | engagement-service | Dataflow→BigQuery | none | 1 d |
| `engagement.reaction` | api-gateway | engagement-service, notification | key: `video_id` | 7 d |
| `user.subscribed` | identity-service | feed-service, notification | key: `user_id` | 7 d |
| `*.dlq` | Pub/Sub | on-call tooling | — | 30 d |

Ordering keys are used *only* where they are required. Ordered delivery serializes a key's
messages, which caps throughput per key — fine for `video_id`, catastrophic if applied to
`engagement.view`.

### Backpressure

The point of backpressure is that **the system slows down instead of falling over**. We
apply it at four levels:

1. **Client.** The web player batches view beacons and honours `Retry-After`. On 429 it stops sending non-essential telemetry entirely.
2. **Gateway.** A token bucket per user/IP (see Rate limiting). Excess is rejected at the edge with 429 — cheap, before it costs a downstream call.
3. **Subscriber.** Pub/Sub `max_outstanding_messages` and `max_outstanding_bytes` bound in-flight work per pod. When a pod is saturated it stops leasing; Pub/Sub's backlog grows and the HPA scales on `num_undelivered_messages`, not CPU.
4. **Database.** Bounded connection pools with a queue timeout. Exceeding the pool returns "busy" fast rather than queueing until the request deadline expires.

```yaml
# Scale on queue depth, not CPU — CPU lags by minutes on IO-bound consumers.
metrics:
  - type: External
    external:
      metric: { name: pubsub.googleapis.com|subscription|num_undelivered_messages }
      target: { type: AverageValue, averageValue: "1000" }
```

The anti-pattern we specifically avoid: **unbounded in-memory buffering**. A consumer that
accepts everything and buffers it converts a throughput problem into an OOM-kill, which
loses the buffer and turns a slowdown into data loss.

### Dead letters

Every subscription has a DLQ after 5 delivery attempts. A message in a DLQ is a bug, not a
retry — it is alerted on, not silently dropped. `tools/dlq-replay/` re-publishes after a fix.

---

## Idempotency, retry, exponential backoff

Pub/Sub is at-least-once and networks are unreliable, so **every mutating operation must be
safe to apply twice.**

### Idempotency keys

Mutating REST endpoints accept `Idempotency-Key`. The gateway (and `upload-service`) store
`key → (status, response_body, expires_at)` in Redis with a 24-hour TTL:

- Key unseen → acquire a lock, execute, store the response, return it.
- Key seen, complete → return the stored response verbatim, never re-execute.
- Key seen, in flight → return `409 Conflict` with `Retry-After`.

Implemented in [`services/upload-service/internal/idempotency`](../services/upload-service/internal/idempotency) and the gateway's `IdempotencyInterceptor`.

### Natural idempotency

Better than a key, where the operation allows it:

- **Likes** are a set membership, not a counter increment: `SET like(user, video) = true` is naturally idempotent. The counter is derived by a periodic recount, not by `+1` per event.
- **Transcode jobs** are keyed by `(video_id, ladder_version)`; a duplicate event finds an existing job and returns it.
- **View events** carry a client-generated `event_id`. engagement-service dedupes on it within a 10-minute window before the counter is touched and before the beacon is mirrored to `engagement.view`; the Dataflow pipeline dedupes again on a shorter window, which catches redelivery into the pipeline itself. See [the data model](02-data-model.md#dedup-runs-in-two-places).

### Backoff

```
delay = min(cap, base * 2^attempt) * (0.5 + rand()*0.5)   # full jitter
base = 100ms, cap = 30s, max_attempts = 5
```

Jitter is not optional. Without it, a thousand pods that failed on the same downstream
outage retry in lockstep and re-create the outage the moment it recovers.

**Retry only what is retryable.** `UNAVAILABLE`, `DEADLINE_EXCEEDED`, `RESOURCE_EXHAUSTED`,
`ABORTED` → retry. `INVALID_ARGUMENT`, `NOT_FOUND`, `PERMISSION_DENIED`,
`FAILED_PRECONDITION` → fail immediately; a retry cannot change the answer.

Shared implementation: [`services/pkg/retry`](../services/pkg/retry) (Go),
`ResilienceConfig` (Spring), `tenacity` policies (FastAPI), `p-retry` wrapper (NestJS).

### Circuit breakers

Retries amplify load on a struggling dependency. Each client wraps its retry policy in a
breaker: 50% failure rate over a 30-request rolling window opens it for 10 s, then one
probe request decides whether to close. Open breaker → immediate degraded response, no
downstream call.

---

## Rate limiting

Three tiers, each with a different purpose:

| Tier | Where | Algorithm | Limit |
|---|---|---|---|
| Edge | Cloud Armor | Per-IP request count | 1000 req/min/IP; auto-ban abusive IPs 10 min |
| API | api-gateway | Token bucket in Redis (Lua, atomic) | Anonymous 60/min · Authenticated 600/min · Upload 10/hour |
| Resource | per service | Concurrency semaphore | Transcode: 100 concurrent jobs/project |

The gateway limiter is a **token bucket**, not a fixed window, because a fixed window
allows 2× the limit across a boundary (600 requests at 11:59:59 plus 600 at 12:00:00). The
bucket refills continuously, so the burst is bounded by the bucket size.

It runs as a single Redis Lua script so that read-decide-write is atomic — a
`GET`/`SET` pair from many pods is a lost-update race that leaks quota under exactly the
load you wrote the limiter for.

Responses carry `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset`, and 429s
carry `Retry-After`. Implemented in
[`services/api-gateway/src/common/rate-limit`](../services/api-gateway/src/common/rate-limit).

---

## Scaling

| Dimension | Mechanism | Signal |
|---|---|---|
| Stateless services | HPA on GKE Autopilot | RPS/pod and p95 latency, not CPU |
| Async consumers | HPA on Pub/Sub backlog | `num_undelivered_messages` |
| Transcoding | Transcoder API (Google-managed) | Job queue depth; no capacity of ours to scale |
| Spanner | Autoscaler | 65% CPU (high-priority), 22.5% storage |
| Bigtable | Cluster autoscaling | 70% CPU, min 3 / max 30 nodes |
| Cache | Memorystore Standard HA | Provisioned; scaled manually per capacity review |

**Why not CPU for the API tier.** A Node.js or JVM service that is latency-bound on a
downstream call sits at low CPU while its queue grows. Scaling on CPU adds pods after the
SLO has already been missed. RPS-per-pod is a leading indicator; p95 latency is the
guardrail.

### The chain that makes that work

Scaling on request rate is only real if something publishes the rate. The path
from a served request to an autoscaler decision is four links, and it fails
silently if any one is missing — the HPA logs "unable to fetch metrics", falls
back to its CPU guardrail, and nothing else says a word:

1. **Every service exports `/metrics`.** Go services via `pkg/metrics`, the
   gateway via `prom-client`. Names and labels are identical across languages so
   one query covers the fleet.
2. **The label is the route *pattern*.** `/v1/videos/{videoID}`, never
   `/v1/videos/9a2b-…`. The concrete path would mint a time series per video and
   take Prometheus down — so the Go middleware resolves the pattern through
   `ServeMux.Handler(r)`, and the gateway reads it in an interceptor, which is
   the only place Nest has finished routing. An unmatched request is labelled
   `unmatched`, because its path is attacker-controlled.
3. **`PodMonitoring` scrapes it** every 15 s, matching the HPA's own sync
   period. It selects on a pod label, so that label has to reach the pod
   *template* — `includeSelectors: false` alone puts it only on the Deployment
   and the scrape matches nothing.
4. **A recording rule turns the counter into a rate.** Services export
   `http_requests_total`, never a pre-computed rate: a rate cannot be
   re-windowed and resets meaninglessly on restart. `http_requests_per_second`
   is derived over a 2-minute window — eight samples, enough to survive a
   missed scrape without smoothing away a real spike.

All four live in [`infra/k8s/base/monitoring.yaml`](../infra/k8s/base/monitoring.yaml)
and [`services/pkg/metrics`](../services/pkg/metrics).

Cold start matters for the JVM services: `identity-service` and `video-service` use CRaC/AOT
where available, a `minReplicas` floor of 3, and `terminationGracePeriodSeconds: 60` so a
scale-down never drops an in-flight request.

---

## Security

Defence in depth; no single control is load-bearing.

| Layer | Control |
|---|---|
| Edge | Cloud Armor: OWASP Top 10 preconfigured rules, geo policy, adaptive DDoS protection |
| Transport | TLS 1.3 to the edge; mTLS between services (Istio/Anthos Service Mesh, `STRICT` mode) |
| Identity | Identity Platform, OIDC; RS256 JWT, 15-min access token, rotating refresh token |
| Authorization | RBAC + per-resource ABAC checked in the owning service, never only at the gateway |
| Secrets | Secret Manager + Workload Identity. No service-account JSON keys anywhere in the repo or images. |
| Data | CMEK on GCS/Spanner/Bigtable; field-level encryption for PII; TLS to every datastore |
| Media | Signed CDN URLs for private/paid content, 1-hour expiry, bound to a client IP prefix |
| Supply chain | Distroless base images, non-root, read-only rootfs, Binary Authorization, Artifact Registry vulnerability scanning |
| Runtime | NetworkPolicy default-deny; egress allowlist; Workload Identity per service account |

**Authorization is never only at the gateway.** The gateway validates the token and injects
`x-user-id`; the owning service re-checks that the caller may act on the resource. A
compromised gateway or an internal caller that skips it must not become a full authorization
bypass.

### Upload-specific threats

- Signed upload URLs are single-use, 30-minute TTL, bound to `Content-Length` and content type.
- The finalize event is verified against the recorded session — a client cannot claim an object it did not upload.
- Uploaded media is scanned (Video Intelligence + hash matching) before publication; the video is `PROCESSING` and unlisted until it clears.
- Transcoding runs on Google-managed infrastructure, so a malicious container/codec payload has no path into our cluster.

---

## Auth and permissions

### Token flow

```
Client ──login──▶ identity-service ──▶ Identity Platform
                        │
        ┌───────────────┴────────────────┐
   access token (JWT, 15 min)     refresh token (opaque, 30 d, rotating)
   RS256, in memory                 httpOnly + Secure + SameSite=Strict cookie
```

The access token is a JWT so the gateway verifies it **locally** with a cached JWKS — no
network hop per request. The trade-off is that a JWT cannot be revoked before it expires,
so we keep the lifetime short (15 min) and maintain a revocation set in Redis for
force-logout, checked only for tokens issued before the last revocation event.

Refresh tokens rotate on every use. Reuse of an already-rotated refresh token indicates
theft and invalidates the entire family.

### Permission model

```
Role   → viewer | creator | moderator | admin
Scope  → video:read video:write video:delete comment:write
         channel:manage moderation:act analytics:read
Rule   → subject × action × resource, evaluated by the resource owner
```

Roles grant scopes; scopes gate endpoints; ABAC rules gate individual resources ("is this
video's owner the caller, or is the video public?"). The claim set stays small — roles and
scopes only, never a list of owned resources, which would be unbounded.

---

## gRPC + Protobuf

Internal service-to-service calls are gRPC over HTTP/2 with Protobuf. The reasons, in order
of how much they matter here:

1. **Multiplexing.** One TCP connection carries all concurrent calls. With 10 services × N pods, HTTP/1.1 connection pools become a real bottleneck.
2. **Payload size.** Protobuf is 3-10× smaller than the equivalent JSON. At 50 k RPS with fan-out, that is a measurable share of intra-cluster bandwidth and of serialization CPU.
3. **Schema as contract.** `buf breaking` runs in CI. A field removal or type change fails the build instead of failing in production.
4. **Deadlines and cancellation are first-class.** A cancelled client call propagates cancellation downstream; no orphaned work.
5. **Streaming.** Used by `feed-service` (server streaming for pagination) and `notification-service` (bidirectional).

Evolution rules, enforced by `buf`:
- Never reuse or renumber a field tag; `reserved` removed tags.
- New fields are optional with sensible zero-value semantics.
- Enums always have an `_UNSPECIFIED = 0` member.
- Breaking changes ship as a new package version (`shany.video.v2`), running side by side until callers migrate.

The **external** API stays REST/JSON (plus WebSocket) — browsers, mobile clients, and
third-party integrators should not need gRPC-Web tooling to call us. The gateway is the
translation boundary.

---

## Related

- [Architecture](00-architecture.md) · [Data model](02-data-model.md) · [Video pipeline](03-video-pipeline.md) · [Runbook](05-runbook.md)
