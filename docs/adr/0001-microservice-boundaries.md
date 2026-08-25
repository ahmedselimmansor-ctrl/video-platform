# ADR-0001: Microservice boundaries and language choices

- **Status:** Accepted
- **Date:** 2026-08-24

## Context

The platform spans four backend runtimes (Spring Boot, Go, NestJS, FastAPI). Using four
languages is only defensible if each is chosen for a property the others lack; otherwise it
is four toolchains, four dependency-update treadmills, and four ways to write the same bug.

## Decision

Services are split by **data ownership and scaling profile**, not by layer. Each service
owns its tables; nobody reads another service's database.

| Service | Language | Why this language |
|---|---|---|
| `identity-service` | Spring Boot | Spring Security is the most mature auth stack available: OIDC, JWT, RBAC, and password hashing are configuration rather than code we maintain. |
| `video-service` | Spring Boot | Transactional, relational, moderate throughput. JPA/Spanner integration and Spring's transaction semantics fit. Shares the identity service's toolchain. |
| `upload-service` | Go | IO-bound, high concurrency, tiny memory footprint. Goroutines suit thousands of concurrent resumable sessions; a 15 MB binary starts instantly. |
| `transcode-service` | Go | Long-lived Pub/Sub consumer with bounded concurrency. Explicit context/cancellation makes the deadline propagation and backpressure model easy to get right. |
| `engagement-service` | Go | Hottest write path in the system. Lowest per-request overhead and predictable GC matter here more than anywhere else. |
| `feed-service` | Go | Fan-out is embarrassingly concurrent; goroutines + errgroup express it directly. |
| `api-gateway` | NestJS | Same language as the web frontend, so types are shared end to end. Excellent WebSocket support. IO-bound aggregation is exactly Node's strength. |
| `notification-service` | NestJS | WebSocket fan-out; shares the gateway's realtime code. |
| `recommendation-service` | FastAPI | The ML ecosystem is Python. Model serving, feature engineering, and Vertex AI clients have no real equivalent elsewhere. |
| `search-service` | FastAPI | Embeddings and vector search are Python-first for the same reason. |

## Consequences

**Accepted costs**
- Four CI pipelines, four base images, four dependency-audit processes.
- Protobuf is the only cross-language contract, so `buf` compatibility checks are load-bearing.
- Engineers cannot move freely between all services without ramp-up.

**Mitigations**
- Uniform observability: OpenTelemetry in every service, identical span and metric names.
- Uniform health contract: `/healthz` (liveness), `/readyz` (readiness), `/metrics`.
- Uniform config: environment variables with the same names across runtimes.
- Shared retry/backoff semantics implemented once per language against a written spec.

**Rejected alternatives**
- *One language for everything.* Would force either Python on the hottest write path or Go for ML serving. Both are worse than the polyglot cost.
- *A modular monolith.* Genuinely simpler, and correct for a smaller team. Rejected because the scaling profiles are extreme and divergent: `engagement-service` needs 100 replicas while `identity-service` needs 3, and a monolith would have to scale the union.
