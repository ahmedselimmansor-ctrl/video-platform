# API contracts

Two surfaces: **REST/JSON** for clients (browser, Android, third parties) and **gRPC/Protobuf**
for service-to-service. The gateway is the only place they meet.

## What is actually wired today

The design above is the target. The current state, so nobody has to read the
code to find out:

| Hop | Transport today |
|---|---|
| Client → gateway | REST/JSON — as designed |
| Gateway → Go services (upload, engagement, feed) | **REST/JSON** |
| Gateway → JVM services (identity, video) | **REST/JSON** |
| Gateway → FastAPI services (recommendation, search) | REST/JSON |

Every Go service **also** serves the gRPC contract in [`proto/`](../proto) on its
gRPC port, and the stubs are generated and compiled in CI — so the contracts are
live, not decorative. What has not happened yet is moving the gateway's own
calls onto them.

The reason to finish that migration is in
[System design § gRPC + Protobuf](01-system-design.md#grpc--protobuf): connection
multiplexing, smaller payloads, and first-class deadline propagation. The reason
it has not blocked anything is that the REST surfaces share the exact same
service layer as the gRPC servers, so the behaviour is identical either way —
only the transport differs.

The JVM services are REST-only; adding gRPC servers there is the remaining
piece.

---

## REST (public)

Base: `https://api.video-platform.app/v1` · Auth: `Authorization: Bearer <access_token>`

### Conventions

| Concern | Convention |
|---|---|
| Pagination | Cursor-based: `?limit=20&cursor=<opaque>` → `{ items, next_cursor }`. Never offset — offset drifts as rows are inserted and gets slower the deeper you page. |
| Errors | RFC 9457 `application/problem+json` |
| Idempotency | `Idempotency-Key` header on every POST that creates something |
| Versioning | URL path (`/v1`). Breaking changes ship as `/v2` alongside. |
| Rate limits | `X-RateLimit-{Limit,Remaining,Reset}` on every response; `Retry-After` on 429 |
| Tracing | `traceparent` (W3C) accepted and propagated |
| Consistency | `X-Write-Token` returned on writes, echoed on reads for read-your-writes |

### Error shape

```json
{
  "type": "https://api.video-platform.app/errors/quota-exceeded",
  "title": "Upload quota exceeded",
  "status": 429,
  "detail": "You have used 10 of 10 uploads in the last hour.",
  "instance": "/v1/uploads",
  "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
  "retry_after": 1820
}
```

`type` is a stable URL clients can switch on; `detail` is human-facing and may change.

### Endpoints

#### Auth

| Method | Path | Notes |
|---|---|---|
| `POST` | `/auth/register` | → 201, sets refresh cookie |
| `POST` | `/auth/login` | → access token + refresh cookie |
| `POST` | `/auth/refresh` | Rotates; reuse of a spent token kills the family |
| `POST` | `/auth/logout` | Revokes the family, adds `jti` to the revocation set |
| `GET` | `/auth/me` | Current principal, roles, scopes |
| `POST` | `/auth/oauth/{provider}` | Google / Apple, via Identity Platform **Not implemented.** The data model allows for it — `password_hash` is nullable for provider accounts — but no endpoint exists yet. |

#### Uploads

```http
POST /v1/uploads
Idempotency-Key: 8f1c...
Content-Type: application/json

{ "filename": "clip.mp4", "content_type": "video/mp4",
  "size_bytes": 524288000, "title": "My clip" }
```

```json
201 Created
{
  "session_id": "0f3d...",
  "video_id": "9a2b...",
  "upload_url": "https://storage.googleapis.com/upload/...",
  "expires_at": "2026-08-24T18:30:00Z",
  "chunk_size": 8388608
}
```

| Method | Path | Notes |
|---|---|---|
| `POST` | `/uploads` | Create session, get signed resumable URL |
| `GET` | `/uploads/{session_id}` | Status + committed byte offset (for resume) |
| `POST` | `/uploads/{session_id}/complete` | Client-side finalize hint; the authoritative trigger is the GCS event |
| `DELETE` | `/uploads/{session_id}` | Abort, delete the staging object |

#### Videos

| Method | Path | Notes |
|---|---|---|
| `GET` | `/videos/{id}` | Watch page payload: metadata + manifests + counters |
| `PATCH` | `/videos/{id}` | Title, description, tags, visibility |
| `DELETE` | `/videos/{id}` | Soft delete |
| `GET` | `/videos/{id}/playback` | Manifest URLs, signed if private |
| `GET` | `/channels/{handle}/videos` | Cursor-paginated |
| `GET` | `/videos/trending?country=EG` | |

#### Engagement

| Method | Path | Notes |
|---|---|---|
| `PUT` | `/videos/{id}/view` | Fire-and-forget beacon; 202. Batched by the client. A PUT, not a POST: the beacon carries a client-generated `eventId` and the server dedupes on it, so a retry sets the same event rather than appending a second one. |
| `PUT` | `/videos/{id}/reaction` | `{"type":"like"\|"dislike"\|"none"}` — a PUT because it is a set, hence idempotent |
| `GET` | `/videos/{id}/comments` | Cursor-paginated |
| `POST` | `/videos/{id}/comments` | Requires `Idempotency-Key` |
| `PUT` | `/videos/{id}/progress` | Watch position checkpoint, every 10 s |
| `GET` | `/me/history` | |

#### Feed and discovery

| Method | Path | Notes |
|---|---|---|
| `GET` | `/feed/home` | Personalised; falls back to chronological if recommendation is down |
| `GET` | `/feed/subscriptions` | Strictly chronological |
| `POST` | `/channels/{id}/subscribe` | |
| `DELETE` | `/channels/{id}/subscribe` | |
| `GET` | `/search?q=...&type=video\|channel` | |

#### Realtime

```
WS /v1/ws        Authorization via ?token= (first frame) then heartbeat every 30 s
  → { "type": "notification", ... }
  → { "type": "live_chat",    ... }
  → { "type": "view_count",   ... }
```

---

## gRPC (internal)

Packages under `videoplatform.*.v1`, defined in [`proto/`](../proto). Never exposed outside the
mesh; mTLS enforced by the service mesh in `STRICT` mode.

| Service | RPCs |
|---|---|
| `videoplatform.identity.v1.IdentityService` | `ValidateToken`, `GetUser`, `BatchGetUsers`, `CheckPermission` |
| `videoplatform.video.v1.VideoService` | `GetVideo`, `BatchGetVideos`, `UpdateVideoStatus`, `ListChannelVideos` |
| `videoplatform.upload.v1.UploadService` | `CreateUploadSession`, `GetUploadSession`, `CompleteUpload` |
| `videoplatform.engagement.v1.EngagementService` | `GetCounters`, `BatchGetCounters`, `RecordView`, `SetReaction`, `GetWatchProgress` |
| `videoplatform.feed.v1.FeedService` | `GetHomeFeed` (server-streaming), `GetSubscriptionFeed`, `FanOut` |

### Cross-cutting metadata

Every internal call carries:

```
x-request-id      correlation across services
x-user-id         set by the gateway after token validation; never trusted from outside
x-user-roles      comma-separated
traceparent       W3C trace context
grpc-timeout      derived from the remaining client budget
```

`x-user-id` is stripped from inbound external requests at the gateway before anything else
runs. A client that sets it must not be able to impersonate a user.

### Deadlines

| Caller → callee | Deadline |
|---|---|
| gateway → identity | 100 ms |
| gateway → video | 250 ms |
| gateway → engagement | 150 ms |
| gateway → feed | 400 ms |
| gateway → recommendation | 300 ms (degrades to chronological on timeout) |
| any → Spanner | 500 ms |

Deadlines are budgets, not timeouts-as-an-afterthought: the callee checks the remaining
budget before starting expensive work and returns `DEADLINE_EXCEEDED` early rather than
doing work whose result will be discarded.

### Schema evolution

`buf breaking` runs against `main` in CI. Enforced rules:

- Field tags are never reused or renumbered; removed tags go in `reserved`.
- New fields are optional and must behave correctly at their zero value.
- Every enum has `_UNSPECIFIED = 0`.
- Breaking changes require a new package version, run side by side, with a documented migration window.

---

## Client SDK generation

| Target | Tool | Output |
|---|---|---|
| Go services | `protoc-gen-go`, `protoc-gen-go-grpc` | `services/pkg/gen/` |
| Spring Boot | `protobuf-gradle-plugin` | `build/generated/source/proto` |
| NestJS | `@grpc/proto-loader` (runtime) | dynamic |
| FastAPI | `grpcio-tools` | `services/*/gen/` |

`make proto` regenerates all of the above. Generated code is gitignored and produced at
build time, so a stale checked-in stub can never disagree with the contract.

The HTTP clients are **not** generated. `web/src/lib/api/queries.ts` and
`mobile/app/src/main/java/app/videoplatform/data/api/VideoPlatformApi.kt` are written by hand against the OpenAPI document the
gateway publishes at `/docs`. Generating them from that document is the obvious next step
and is not done — so today a gateway change that breaks a client is caught by review and
by the smoke test, not by a failing build.
