# Video pipeline

From the creator pressing "upload" to a viewer seeing the first frame.

```
 ┌────────┐  1. init      ┌───────────────┐  2. session row   ┌─────────┐
 │ Client │──────────────▶│ upload-service│──────────────────▶│ Spanner │
 └───┬────┘◀──────────────└───────────────┘                   └─────────┘
     │      3. signed resumable URL
     │
     │ 4. PUT bytes directly (chunked, resumable) 
     ▼
 ┌──────────────────┐  5. object.finalize   ┌──────────┐
 │ GCS: video-platform-uploads│─────────Eventarc────▶│ Pub/Sub  │
 └──────────────────┘                       └────┬─────┘
                                                 │ 6. video.uploaded
                                     ┌───────────▼────────────┐
                                     │   transcode-service    │
                                     └───────────┬────────────┘
                          7. CreateJob           │
                                     ┌───────────▼────────────┐
                                     │  Transcoder API (GCP)  │
                                     │  ABR ladder + HLS/DASH │
                                     └───────────┬────────────┘
                                     8. renditions + manifests
                                     ┌───────────▼────────────┐
                                     │  GCS: video-platform-media      │
                                     └───────────┬────────────┘
                            9. video.transcoded  │
              ┌──────────────────────────────────┴─────────────────────┐
              ▼                                                        ▼
      video-service                                          notification-service
      (status=ready)                                          (subscriber push)
              │
              │ 10. video.published (owner, title, thumbnail)
              ▼
      feed-service
      (fan-out)
              │
                                    11. Media CDN pulls on first request
                                                 ▼
                                            ┌─────────┐
                                            │ Viewer  │
                                            └─────────┘
```

---

## 1–4. Upload

### Why resumable, direct-to-GCS

A 4 GB upload over a mobile connection will be interrupted. A proxied upload through our
pods would mean: our pods hold the bytes, our HPA scales on upload bandwidth, and an
interruption restarts from zero. Instead:

- `upload-service` creates a **GCS resumable session** and hands the client the session URI.
- The client PUTs chunks (8 MB) directly to GCS with `Content-Range` headers.
- On interruption the client queries the session for the committed offset and continues.
- Our compute never sees a video byte. Upload capacity is GCS's problem.

The signed URL is scoped tightly: single object name, exact `Content-Type`, maximum
`Content-Length`, 30-minute expiry. See
[`services/upload-service/internal/storage/storage.go`](../services/upload-service/internal/storage/storage.go).

### Idempotency

`POST /v1/uploads` accepts `Idempotency-Key`. A retry of the same key returns the *same*
session URI rather than creating a second one — otherwise a flaky client turns one upload
into several orphaned staging objects.

Enforced by the unique index `upload_sessions_by_idem` on `(user_id, idempotency_key)`, so
the guarantee holds across pods without distributed locking.

### Validation

| Check | Where | Limit |
|---|---|---|
| MIME type | `upload-service` on init | `video/mp4`, `video/quicktime`, `video/x-matroska`, `video/webm` |
| Declared size | `upload-service` on init | 16 GB (creator tier), 2 GB (default) |
| Actual size | finalize event | Must match the session's declared size |
| Quota | `upload-service` on init | 10 uploads/hour, 50/day |
| Real content type | `transcode-service` | ffprobe on the first 1 MB; a `.mp4` that is not video is rejected |

---

## 5–6. Event delivery

Eventarc turns a GCS `object.finalize` into a Pub/Sub message. `transcode-service`
subscribes with:

```
ack_deadline           = 60s     (extended automatically while the job runs)
max_delivery_attempts  = 5  →  video.uploaded.dlq
max_outstanding_messages = 50    (backpressure — bounded in-flight jobs per pod)
```

The handler is idempotent on `(video_id, ladder_version)`: a redelivered event finds the
existing Transcoder job and acks without creating a duplicate.

**The object name is not trusted.** The handler looks up the `upload_sessions` row by
object name and verifies it is `in_progress`, owned by a real user, and not expired. An
object appearing in the bucket without a matching session is quarantined and alerted on.

---

## 7–8. Transcoding

We use the **Transcoder API** rather than running ffmpeg ourselves. The trade-off:

| | Transcoder API | Self-hosted ffmpeg on GKE |
|---|---|---|
| Ops burden | None | Node pools, GPU quota, job queue, retries, spot preemption |
| Cost at low volume | Higher per minute | Lower if nodes stay busy |
| Cost at high volume | Predictable | Cheaper if utilisation > ~60% |
| Codec/format support | Managed, current | Ours to maintain |
| Security | Untrusted media never runs in our cluster | Malicious media decodes next to our workloads |

The security row is what decides it. Media decoders are a historically rich source of
memory-corruption bugs; running untrusted user video through them inside our own cluster
means one crafted file is a container escape away from our data plane. See
[ADR-0003](adr/0003-transcoder-api.md) for the cost model and the threshold at which
self-hosting becomes worth revisiting.

### ABR ladder

| Rendition | Resolution | Video bitrate | Codec | Audio |
|---|---|---|---|---|
| 144p | 256×144 | 120 kbps | H.264 baseline | 64 kbps AAC |
| 240p | 426×240 | 300 kbps | H.264 baseline | 64 kbps AAC |
| 360p | 640×360 | 700 kbps | H.264 main | 128 kbps AAC |
| 480p | 854×480 | 1.2 Mbps | H.264 main | 128 kbps AAC |
| 720p | 1280×720 | 2.5 Mbps | H.264 high | 128 kbps AAC |
| 1080p | 1920×1080 | 4.5 Mbps | H.264 high | 192 kbps AAC |
| 1440p | 2560×1440 | 9 Mbps | VP9 / H.265 | 192 kbps AAC |
| 2160p | 3840×2160 | 18 Mbps | VP9 / H.265 | 192 kbps AAC |

Renditions above the source resolution are skipped — upscaling costs money and adds
nothing. The ladder is versioned (`ladder_version`) so a future change can re-encode the
catalogue selectively rather than all at once.

**Segment duration is 4 s** for VOD, 2 s for the lowest rendition, 1 s for live. Shorter
segments mean faster startup and quicker adaptation but more requests and more manifest
overhead; 4 s is the point where the CDN request rate stays reasonable and adaptation is
still responsive.

The ladder definition lives in
[`services/transcode-service/internal/ladder/ladder.go`](../services/transcode-service/internal/ladder/ladder.go)
and is the single place that decides encoding parameters.

### Outputs

```
gs://video-platform-media/{video_id}/
  master.m3u8          HLS multivariant manifest
  manifest.mpd         DASH manifest
  hls/{rendition}/
    index.m3u8
    seg-00000.ts …
  dash/{rendition}/
    init.mp4
    seg-00000.m4s …
  thumbs/
    default.jpg  medium.jpg  high.jpg  maxres.jpg
    storyboard.vtt  storyboard-{n}.jpg   (scrub previews)
```

Both HLS and DASH are produced: HLS for Safari/iOS (where MSE-based DASH is unavailable on
iPhone), DASH everywhere else. The extra packaging cost is small because both formats
reference the same encoded renditions.

### Cache headers

| Object | `Cache-Control` |
|---|---|
| `seg-*.ts`, `seg-*.m4s`, `init.mp4` | `public, max-age=31536000, immutable` |
| `index.m3u8`, `master.m3u8`, `manifest.mpd` | `public, max-age=5` |
| `thumbs/*` | `public, max-age=86400` |
| Live manifests | `public, max-age=1` |

Segments are immutable and content-addressed by path, so they can be cached forever. All
of the freshness logic lives in the tiny manifest. This is what makes a ~96% edge hit rate
achievable.

---

## 9. Publication

Publication is two hops, not one.

`transcode-service` publishes `video.transcoded` with ordering key `video_id`. Two
consumers react:

1. **video-service** — flips `status` to `ready`, writes manifest URLs, invalidates `video:meta:{id}`, and if `visibility=public` sets `published_at`.
2. **notification-service** — pushes to subscribers with `notify=all`, rate-limited to 3 notifications per channel per day.

video-service then publishes **`video.published`**, and **feed-service** fans that out to
subscribers (write-fanout under the threshold, read-fanout above it).

The extra hop is deliberate. `video.transcoded` comes from transcode-service, which knows
renditions and durations but not who owns the video or what it is called — and a feed row
needs a title and a thumbnail. The alternative is feed-service calling back to video-service
for every event, which puts video-service's availability directly in the fan-out path. The
service that owns the metadata emits it instead.

The subscription is filtered server-side on `attributes.visibility = "public"`, so a private
or unlisted upload never reaches the fan-out at all rather than relying on the consumer to
remember the check.

On failure the job retries with exponential backoff; after 5 attempts the video moves to
`status=failed`, the creator is notified with the concrete reason, and the DLQ message is
alerted on.

---

## 10. Delivery

### Media CDN

```
Client → Media CDN edge ──hit(96%)──▶ bytes
                        └─miss──▶ origin shield ──▶ GCS multi-region
```

- **Origin shield** collapses a miss storm: 500 edges missing the same new segment produce one origin fetch, not 500.
- **Cache fill on first request**, not pre-warm — except for videos from channels above a subscriber threshold, whose first two segments are pre-warmed at publish time to protect the launch-minute experience.
- **`serve_while_stale = 86400`** — an origin outage degrades to "no new content" rather than "nothing plays".
- **Signed requests** for private/paid content: short-lived, IP-prefix-bound tokens generated by `video-service`.

### Player behaviour

The web player ([`web/src/components/player`](../web/src/components/player)) uses `hls.js`,
falling back to native HLS on Safari. Startup strategy:

1. Start at **360p**, not at the bandwidth estimate — a wrong high guess costs a stall, and a stall is worse than 4 seconds of soft picture.
2. Fetch 3 segments, measure real throughput, then let ABR take over.
3. Buffer target 30 s forward, 10 s back.
4. On two stalls within 30 s, drop one rendition and pin for 60 s — oscillating between renditions looks worse than sitting one step low.

Android uses Media3/ExoPlayer with the equivalent `AdaptiveTrackSelection` configuration.

### Metrics that matter

| Metric | Target | Alert |
|---|---|---|
| Startup time (first frame) | p95 < 1.5 s | p95 > 2.5 s for 5 min |
| Rebuffer ratio | < 0.5% | > 1.5% for 5 min |
| CDN hit rate | > 95% | < 90% for 10 min |
| Transcode latency (1 min of video) | p95 < 45 s | p95 > 120 s |
| Upload success rate | > 99% | < 97% for 10 min |

These come from the player's own beacons, not from server-side inference — only the client
knows whether the picture actually moved.

---

## Live streaming

Live uses the **Live Stream API** with the same delivery path:

```
OBS/RTMP ──▶ Live Stream API input endpoint ──▶ HLS/DASH (1s segments) ──▶ Media CDN
                          │
                          └──▶ automatic VOD archive to GCS ──▶ normal VOD pipeline
```

- Glass-to-glass latency ~5 s in low-latency HLS mode.
- Live chat is a separate path: WebSocket via `notification-service`, backed by a Redis stream per broadcast, with per-user rate limiting (1 message/2 s) and slow-mode controls.
- The archive re-enters the VOD pipeline at step 6, so a finished broadcast becomes an ordinary video with no special-casing downstream.
