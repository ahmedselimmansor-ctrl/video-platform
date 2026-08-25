# Shany — Social Media Video Platform

A YouTube-scale video platform built as microservices on Google Cloud Platform.

```
Upload ──▶ GCS ──▶ Transcoder API ──▶ HLS/DASH renditions ──▶ Media CDN ──▶ Player
   │                     │
   └── Pub/Sub ──────────┴──▶ Metadata (Spanner) + Counters (Bigtable) + Analytics (BigQuery)
```

## Service map

| Service | Language | HTTP | gRPC | Primary store | Responsibility |
|---|---|---|---|---|---|
| `api-gateway` | NestJS | 3000 | — | Redis | BFF, edge auth, rate limiting, WebSocket fanout |
| `identity-service` | Spring Boot | 8081 | — | Postgres/Spanner | Users, sessions, JWT issuance, RBAC/ABAC |
| `video-service` | Spring Boot | 8082 | — | Postgres/Spanner | Video catalog, metadata, visibility, playlists |
| `upload-service` | Go | 8083 | 9083 | Postgres + GCS | Resumable uploads, signed URLs, idempotency |
| `transcode-service` | Go | 8084 | — | Postgres + GCS | Transcoder API jobs, ABR ladder, manifests |
| `engagement-service` | Go | 8085 | 9085 | Bigtable + Postgres | Views, likes, comments, watch progress |
| `feed-service` | Go | 8086 | 9086 | Bigtable | Subscriptions, home/trending timelines |
| `recommendation-service` | FastAPI | 8087 | — | BigQuery + Redis | Candidate generation + ranking |
| `search-service` | FastAPI | 8088 | — | Postgres FTS / Vertex | Full-text + semantic search |
| `notification-service` | NestJS | 8089 | — | Postgres + FCM | Pub/Sub → WebSocket/FCM delivery |

The gateway calls every service over HTTP today. The Go services additionally
serve the gRPC contracts in [`proto/`](proto); `transcode-service` is a Pub/Sub
consumer and serves neither. See
[API contracts § what is actually wired](docs/04-api-contracts.md#what-is-actually-wired-today).

Clients: [`web/`](web) (Next.js 15, Tailwind, shadcn/ui, Zustand + TanStack Query) and
[`mobile/`](mobile) (Kotlin, Jetpack Compose, Media3/ExoPlayer).

## Repository layout

```
docs/          Architecture, system-design rationale, runbooks
proto/         Protobuf contracts (buf) — the source of truth for gRPC APIs
services/      One directory per microservice
web/           Next.js frontend
mobile/        Android app (Kotlin)
infra/
  terraform/   GCP: GKE Autopilot, Spanner, Bigtable, BigQuery, GCS, Media CDN, LB
  k8s/         Kustomize bases + overlays, HPA, PDB, NetworkPolicy
deploy/        docker-compose for local development
pipelines/     Dataflow streaming jobs (Apache Beam)
tools/
  ci/          Consistency guards CI runs (see below)
  secrets/     Secret Manager to Kubernetes sync, and key generation
  smoke/       End-to-end HTTP driver
  dlq-replay/  Re-publishes dead-lettered messages after a fix
```

## Quick start (local)

```bash
make bootstrap
```

Then bring up the dependency plane — Postgres, Redis, the Pub/Sub and Bigtable
emulators, a fake GCS server, and Jaeger:

```bash
make infra-up
```

The Pub/Sub emulator publishes on host port 8087, which collides readily.
Nothing inside the compose network uses the host port, so it is safe to move:

```bash
PUBSUB_EMULATOR_PORT=8187 make infra-up
```

Run everything:

```bash
make dev
```

| URL | What |
|---|---|
| http://localhost:3001 | Web app |
| http://localhost:3000 | API gateway |
| http://localhost:3000/docs | OpenAPI |
| https://localhost:4443 | fake-gcs-server (GCS stand-in) |
| http://localhost:16686 | Jaeger, for traces |

## Documentation

- [Architecture](docs/00-architecture.md) — components, request paths, failure domains
- [System design](docs/01-system-design.md) — CAP/PACELC, sharding, backpressure, idempotency
- [Data model](docs/02-data-model.md) — Spanner schema, Bigtable row keys, BigQuery tables
- [Video pipeline](docs/03-video-pipeline.md) — upload → transcode → package → deliver
- [API contracts](docs/04-api-contracts.md) — REST surface and gRPC services
- [Runbook](docs/05-runbook.md) — SLOs, alerts, rollout, incident procedures

## Make targets

```bash
make bootstrap    # install all toolchains and dependencies
make infra-up     # docker-compose dependency plane
make dev          # run every service locally
make proto        # regenerate gRPC stubs for all languages
make test         # run every test suite
make smoke        # drive the real HTTP paths end to end
make lint         # run every linter
make build        # build all container images
make tf-plan      # terraform plan against the dev project

make secrets-keygen   # generate the signing keys Terraform deliberately does not hold
make secrets-check    # report which secrets have no value yet, changing nothing
make secrets-sync     # bridge Secret Manager into the Kubernetes Secrets
make pipeline-launch  # launch the watch-events Dataflow job
```

Provisioning a new environment is two Terraform applies, for a reason worth
knowing before the first one: see
[the runbook](docs/05-runbook.md#provisioning-a-new-environment).

`make smoke` compiles the Go services, runs them against the local dependency
plane, and drives the paths the gateway actually calls. It exists because unit
tests cannot catch a service that never registered a route — the gateway would
simply 503 in production while every test stayed green. It caught exactly that,
twice.

## Verification status

| Area | How it is verified |
|---|---|
| Go services | `go vet`, unit tests, and the end-to-end smoke test |
| JVM services | Gradle `build` + tests on JDK 21 |
| NestJS | `tsc`, ESLint (type-aware), Jest against a real Redis |
| FastAPI | pytest |
| Web | `tsc`, Vitest, `next build` |
| Android | `assembleDebug` against the Android SDK |
| Terraform | `fmt -check` and `validate` |
| Kubernetes | `kubectl kustomize` per overlay |
| Protobuf | `buf lint` and `buf breaking` against `main` |

### Consistency guards

Unit tests cannot see across a boundary. Most of what actually broke here was
configuration referring to something nothing provided — a subscription no
service consumed, a manifest naming a ConfigMap key the overlay did not define,
a NetworkPolicy allowing a call in one direction only. Each of those looks
correct in review and fails silently in production, so each became a check CI
runs on every push:

| Guard | What it refuses to let through |
|---|---|
| `tools/ci/check-workflow-matrix.py` | A workflow referencing a matrix key its job does not define. GitHub expands it to the empty string and runs the step somewhere else. |
| `tools/ci/check-messaging-wiring.py` | A topic or subscription declared but not wired, in either direction. Unconsumed subscriptions grow an unacked backlog while the feature silently never happens. |
| `tools/ci/check-manifest-refs.py` | A manifest reading a ConfigMap key or Secret that nothing creates — including the whole Terraform → sync → manifest chain. |
| `tools/ci/check-network-policies.py` | A NetworkPolicy allowing traffic at one end only, a `from`-less rule admitting the entire cluster, or a service the metrics collector cannot reach. |
| `tools/ci/check-doc-links.py` | A doc pointing at a file, heading, or path that does not exist — found while following the runbook's own DLQ replay command, which named a tool that was not there. |

Every one of them was written after finding the bug it now catches, and each is
tested against that bug.
| Migrations | applied to real Postgres, then re-applied to prove idempotency |

All of it runs in [CI](.github/workflows/ci.yml) on every pull request.
