# Architecture

## Layers

Traffic flows through five layers. Each layer has a distinct failure domain, and each
boundary is a place where we can shed load.

```
                        ┌───────────────────────────────────┐
   Global Edge          │  Cloud DNS · Global LB (Anycast)  │
                        │  Cloud Armor (WAF/DDoS)           │
                        │  Media CDN (video) · Cloud CDN    │
                        └────────────────┬──────────────────┘
                                         │ single anycast VIP
                        ┌────────────────▼──────────────────┐
   Ingress              │  API Gateway (NestJS) on GKE      │
                        │  Identity Platform · Cloud Endpts │
                        └────────────────┬──────────────────┘
                                         │ gRPC (mTLS, Protobuf)
        ┌────────────────────────────────┼────────────────────────────────┐
        │                                │                                │
┌───────▼────────┐  ┌──────────▼───────┐  ┌────────▼────────┐  ┌──────────▼──────┐
│ identity       │  │ video · upload   │  │ engagement      │  │ recommendation  │
│ (Spring Boot)  │  │ (Spring/Go)      │  │ feed (Go)       │  │ search (FastAPI)│
└───────┬────────┘  └──────────┬───────┘  └────────┬────────┘  └──────────┬──────┘
        │                      │                   │                      │
        └──────────────────────┴─────────┬─────────┴──────────────────────┘
                                         │ Pub/Sub · Eventarc · Cloud Tasks
        ┌────────────────────────────────┼────────────────────────────────┐
┌───────▼──────┐ ┌─────────▼──────┐ ┌────▼─────────┐ ┌──────▼──────┐ ┌────▼──────┐
│ Spanner      │ │ Bigtable       │ │ Cloud Storage│ │ Memorystore │ │ BigQuery  │
│ metadata     │ │ counters/feeds │ │ media        │ │ hot cache   │ │ analytics │
└──────────────┘ └────────────────┘ └──────────────┘ └─────────────┘ └───────────┘
```

## Why one anycast VIP

A Global External Application Load Balancer gives us a **single anycast IP announced from
every Google PoP**. A viewer in Cairo and a viewer in São Paulo resolve the same address
and enter Google's backbone at their nearest edge; the traffic then rides private fibre to
the nearest healthy backend rather than the public internet. This removes the two classic
problems of regional endpoints:

- No per-region DNS records to keep in sync, and no DNS-TTL-shaped failover delay.
- Failover is a BGP/health-check concern handled inside the LB, not a client concern.

Premium Network Tier is required for this — Standard Tier terminates traffic in the region
where the IP lives, which defeats the entire design. This is a deliberate cost decision,
documented in [ADR-0002](adr/0002-premium-tier.md).

## Read vs. write paths

The two paths have almost nothing in common, and we size them independently.

### Watch path (hot, ~99% of requests)

```
Player → Media CDN ──(cache hit ~96%)──▶ segment bytes
                   └─(miss)─▶ GCS origin (multi-region bucket)

Player → LB → api-gateway → video-service   (metadata, Redis-cached)
                          → engagement-svc  (view beacon, fire-and-forget)
```

Video segments never touch our compute. A `.ts`/`.m4s` segment is an immutable object in
GCS with `Cache-Control: public, max-age=31536000, immutable`; Media CDN serves it from the
edge indefinitely. Only the manifest and the metadata call reach the origin, and the
manifest is cached for 5 s (VOD) or 1 s (live).

### Upload path (cold, expensive, async)

```
Client → upload-service → signed resumable URL → GCS (direct, bypasses our compute)
                                                   │
                                          Eventarc │ object.finalize
                                                   ▼
         Pub/Sub `video.uploaded` → transcode-service → Transcoder API
                                                   │
                                     Pub/Sub `video.transcoded`
                                                   ▼
                                  video-service (publish) + feed-service (fan-out)
```

Bytes never traverse our pods. The client PUTs directly to GCS using a V4 signed URL, so
upload throughput is bounded by GCS, not by our HPA. The upload service only mints URLs,
tracks session state, and validates the finalize event.

## Failure domains

| Blast radius | Contained by |
|---|---|
| One pod | Readiness probe + PDB; LB drains in ≤10 s |
| One zone | GKE Autopilot spreads across ≥3 zones; Spanner/Bigtable are multi-zone |
| One region | Multi-region GCS + Spanner `nam-eur-asia1`; LB routes to next-closest backend |
| One service | Circuit breaker in the gateway returns a degraded response, not a 500 |
| Media CDN | Origin shield absorbs the miss storm; GCS multi-region survives it |

Degraded responses are explicit product decisions, not accidents:

- `recommendation-service` down → home feed falls back to `feed-service` chronological.
- `engagement-service` down → counters render from the last cached value with a stale badge; view beacons buffer client-side.
- `search-service` down → search box returns the trending list with an inline notice.

## Data placement

| Data | Store | Why |
|---|---|---|
| Users, videos, playlists, subscriptions | **Spanner** | Externally consistent, globally distributed, relational. Uploads and account changes must never lose a write. |
| View counts, like counts, watch history, feeds | **Bigtable** | Millions of counter increments/sec; single-row atomicity is enough; no joins. |
| Video/thumbnail/manifest bytes | **Cloud Storage** | Multi-region, 11-nines durability, native CDN origin. |
| Session cache, hot metadata, rate-limit buckets | **Memorystore (Redis)** | Sub-ms p99, per-region. Loss is survivable — everything is rebuildable. |
| Watch events, impressions, funnels | **BigQuery** (via Dataflow) | Petabyte analytics. Feeds creator dashboards, and the measured watch-quality signal the ranker uses — refreshed on an interval, never queried from a request. |
| Comments, notifications | **Postgres (Cloud SQL)** | Moderate volume, relational, and the ops model is simpler than Spanner for these. |

Local development substitutes Postgres for Spanner (the schema is written to be portable),
the Bigtable emulator for Bigtable, and fake-gcs-server for GCS — which speaks the resumable-upload API, so the signed-session flow works end to end rather than only in production. See [`deploy/docker-compose.yml`](../deploy/docker-compose.yml).

## Synchronous vs. asynchronous

The rule: **a request blocks only on what the user must see before the response renders.**

Synchronous (gRPC, deadline ≤ 250 ms):
- gateway → identity (token introspection, usually cache-hit)
- gateway → video (metadata for the watch page)
- gateway → engagement (counter read)

Asynchronous (Pub/Sub, at-least-once):
- view beacons, like/unlike, watch-progress checkpoints
- transcode lifecycle, thumbnail generation, moderation scan
- feed fan-out, notification delivery, analytics export

Every async consumer is idempotent because Pub/Sub is at-least-once. See
[System design § Idempotency](01-system-design.md#idempotency-retry-exponential-backoff).

## Related documents

- [System design](01-system-design.md) — the theory and the numbers
- [Data model](02-data-model.md) — schemas and row keys
- [Video pipeline](03-video-pipeline.md) — the transcode ladder
- [API contracts](04-api-contracts.md) — REST + gRPC surface
