# ADR-0002: Premium Network Tier and a single anycast VIP

- **Status:** Accepted
- **Date:** 2026-08-24

## Context

GCP offers two network tiers. Standard Tier egresses over the public internet from the
region where the resource lives. Premium Tier egresses over Google's private backbone and
supports a **global** external Application Load Balancer with one anycast IP announced from
every PoP.

Premium egress costs roughly 20-40% more per GB depending on region and volume.

## Decision

Use Premium Tier with a single global anycast VIP for all user-facing traffic.

## Rationale

1. **A global LB requires it.** Standard Tier only supports regional load balancers. Without Premium we would need per-region IPs plus DNS-based geo-routing — which means failover is bounded by DNS TTLs and by resolvers that ignore them, and clients cache a dead IP for minutes.

2. **Latency.** Traffic enters Google's network at the PoP nearest the user rather than traversing the public internet to our region. For a viewer in Cairo hitting a `europe-west` backend this is typically 40-80 ms of round-trip saved, before any application work happens.

3. **The video bytes are not on this path anyway.** The overwhelming majority of egress by volume is video segments served by Media CDN, which is priced separately from network tier. The Premium premium applies to API traffic — Protobuf and JSON payloads measured in kilobytes. The actual cost delta is small relative to the total bill.

4. **DDoS posture.** Cloud Armor's adaptive protection and the anycast VIP together absorb volumetric attacks across Google's global capacity instead of concentrating them on one region's ingress.

## Consequences

- Higher per-GB egress on API traffic; negligible in absolute terms because CDN carries the volume.
- One IP to allowlist, one certificate, one WAF policy — meaningfully simpler operationally.
- Regional failover is handled by LB health checks in seconds, with no DNS involvement.
- We are more tightly coupled to GCP's LB. Accepted: the alternative (self-managed anycast) is not a serious option at this team size.

## Revisit if

API egress alone exceeds ~200 TB/month, at which point the tier delta becomes large enough
to justify modelling a hybrid: Premium for the API VIP, Standard for bulk internal transfer.
