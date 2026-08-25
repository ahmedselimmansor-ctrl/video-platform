# ADR-0003: Managed Transcoder API over self-hosted ffmpeg

- **Status:** Accepted
- **Date:** 2026-08-24

## Context

Transcoding is the most expensive compute in the platform. Two options:

1. **Transcoder API** — Google-managed, per-output-minute pricing, no infrastructure.
2. **Self-hosted ffmpeg** on GKE, ideally on spot/preemptible nodes with GPU acceleration.

## Decision

Use the Transcoder API. Revisit at the volume threshold below.

## Rationale

### Security is the deciding factor

Media decoders parse untrusted, attacker-controlled binary input. libav/ffmpeg has a long
history of memory-corruption CVEs, and a video file is the ideal delivery vehicle: users
are *supposed* to upload arbitrary ones. Running that decode inside our cluster puts
attacker-influenced parsing next to our service accounts, our secrets, and our data plane,
with a container escape as the only thing in between.

The Transcoder API moves that boundary into Google's infrastructure. A malicious upload
crashes a job we do not own, in an account that has no access to ours.

### Cost model

Approximate, `us-central1`, H.264 SD/HD output minutes:

| Monthly output minutes | Transcoder API | Self-hosted (spot n2d + NVENC, 60% util) |
|---|---|---|
| 100 k | ~$800 | ~$1,400 (dominated by idle + ops) |
| 1 M | ~$8,000 | ~$5,500 |
| 10 M | ~$80,000 | ~$34,000 |

Self-hosting wins on raw compute above roughly 500 k output minutes/month — but the table
omits the engineering cost: a job queue, retry and preemption handling, GPU quota
management, node-pool tuning, ffmpeg version upgrades, and a security process for decoder
CVEs. That is comfortably a full-time role.

### Operational

- No node pools, no GPU quota, no spot-preemption logic.
- Retries, scaling, and format support are Google's problem.
- Output goes straight to GCS with the manifests already packaged.

## Consequences

- Higher marginal cost per minute at high volume.
- Less control over encoder parameters — we cannot use a custom AV1 tuning or a bespoke per-title ladder without moving off the managed API.
- Vendor coupling: `transcode-service` is written against the Transcoder API. The ladder definition is isolated in `internal/ladder` and the job submission behind a `Transcoder` interface, so a future ffmpeg backend is an implementation swap rather than a rewrite.

## Revisit if

- Sustained volume exceeds **1 M output minutes/month**, *and*
- We can run untrusted decode in a hardened sandbox (gVisor / Confidential Space / a dedicated project with no data access), *and*
- We have an owner for encoder operations.

All three must hold. The cost saving alone does not justify moving untrusted decode next to
our data.
