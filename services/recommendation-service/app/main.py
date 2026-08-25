"""recommendation-service: candidate generation and ranking for the home feed.

The service is deliberately degradable. Every upstream call has a deadline and a
fallback, because a feed is a suggestion: a slow personalised feed is worse than
a fast generic one, and an empty page is worse than either.
"""

from __future__ import annotations

import asyncio
import logging
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import UTC, datetime
from typing import Annotated

import httpx
from fastapi import FastAPI, Header, HTTPException, Query, Request
from fastapi.responses import JSONResponse
from pydantic import BaseModel, Field
from pydantic_settings import BaseSettings

from app.candidates import CandidateGenerator
from app.ranking import Candidate, Source, ViewerContext, rank

logger = logging.getLogger("recommendation")


class Settings(BaseSettings):
    http_port: int = 8087
    env: str = "dev"

    video_service_url: str = "http://localhost:8082"
    engagement_service_url: str = "http://localhost:8085"
    feed_service_url: str = "http://localhost:8086"
    redis_url: str = "redis://localhost:6379"

    #: The slice of the request budget this service is allowed to spend, from
    #: docs/04-api-contracts.md#deadlines. The gateway gives up at 300ms, so
    #: anything slower than this is work whose result nobody will see.
    upstream_timeout_seconds: float = 0.2
    #: Candidate pool size. Large enough that ranking has real choices, small
    #: enough that scoring stays trivial.
    candidate_pool: int = 300


settings = Settings()


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncIterator[None]:
    # One shared client with a connection pool. Creating a client per request
    # means a TCP and TLS handshake per request, which alone would blow the
    # latency budget.
    app.state.http = httpx.AsyncClient(
        timeout=httpx.Timeout(settings.upstream_timeout_seconds),
        limits=httpx.Limits(max_connections=100, max_keepalive_connections=20),
    )
    app.state.generator = CandidateGenerator(
        http=app.state.http,
        video_service_url=settings.video_service_url,
        engagement_service_url=settings.engagement_service_url,
        feed_service_url=settings.feed_service_url,
    )
    try:
        yield
    finally:
        await app.state.http.aclose()


app = FastAPI(
    title="Shany recommendation service",
    version="1.0.0",
    lifespan=lifespan,
    docs_url=None if settings.env == "prod" else "/docs",
)


class FeedItem(BaseModel):
    video_id: str
    owner_id: str
    published_at: datetime
    reason: str
    score: float
    progress_ms: int | None = None
    #: Only exposed outside production; useful when explaining a ranking.
    score_breakdown: dict[str, float] | None = None


class FeedResponse(BaseModel):
    items: list[FeedItem]
    #: True when one or more candidate sources were unavailable, so the caller
    #: can decide whether to show a "showing popular videos instead" hint.
    degraded: bool = False
    generated_at: datetime = Field(default_factory=lambda: datetime.now(UTC))


@app.get("/v1/recommendations", response_model=FeedResponse)
async def recommendations(
    request: Request,
    limit: Annotated[int, Query(ge=1, le=100)] = 20,
    country: Annotated[str, Query(max_length=2)] = "US",
    x_user_id: Annotated[str | None, Header()] = None,
) -> FeedResponse:
    """Ranked home feed for a viewer.

    Anonymous callers get trending, which is the honest answer when there is no
    history to personalise against.
    """
    generator: CandidateGenerator = request.app.state.generator

    if not x_user_id:
        candidates, degraded = await generator.trending(country, settings.candidate_pool)
        viewer = ViewerContext(user_id="anonymous", country=country)
    else:
        viewer, candidates, degraded = await generator.for_viewer(
            x_user_id, country, settings.candidate_pool
        )

    ranked = rank(candidates, viewer, limit=limit)

    return FeedResponse(
        items=[_to_item(c) for c in ranked],
        degraded=degraded,
    )


def _to_item(candidate: Candidate) -> FeedItem:
    return FeedItem(
        video_id=candidate.video_id,
        owner_id=candidate.owner_id,
        published_at=candidate.published_at,
        reason=str(candidate.source),
        score=round(candidate.score, 4),
        progress_ms=candidate.progress_ms,
        # Never in production: the breakdown is debugging surface, and exposing
        # ranking internals publicly invites gaming.
        score_breakdown=None if settings.env == "prod" else candidate.score_breakdown,
    )


@app.get("/healthz")
async def healthz() -> dict[str, str]:
    """Liveness only. Checking dependencies here would restart every pod at
    once during a downstream blip."""
    return {"status": "ok"}


@app.get("/readyz")
async def readyz(request: Request) -> JSONResponse:
    """Readiness. Reports degraded rather than unready when an upstream is
    down, because trending still works without them."""
    client: httpx.AsyncClient = request.app.state.http
    try:
        response = await client.get(f"{settings.video_service_url}/healthz", timeout=1.0)
        upstream_ok = response.status_code == 200
    except httpx.HTTPError:
        upstream_ok = False

    return JSONResponse(
        {"status": "ready", "checks": {"video_service": "ok" if upstream_ok else "degraded"}}
    )


@app.exception_handler(HTTPException)
async def problem_handler(request: Request, exc: HTTPException) -> JSONResponse:
    """RFC 9457 responses, matching every other service in the platform."""
    return JSONResponse(
        status_code=exc.status_code,
        media_type="application/problem+json",
        content={
            "type": f"https://api.shany.app/errors/{_slug(exc.status_code)}",
            "title": exc.detail if isinstance(exc.detail, str) else "Request failed",
            "status": exc.status_code,
            "instance": str(request.url.path),
            "trace_id": request.headers.get("x-request-id"),
        },
    )


def _slug(status: int) -> str:
    return {
        400: "bad-request",
        401: "unauthorized",
        403: "forbidden",
        404: "not-found",
        422: "validation-failed",
        429: "rate-limited",
        503: "unavailable",
        504: "deadline-exceeded",
    }.get(status, "internal" if status >= 500 else "bad-request")


# Re-exported for the tests and for candidates.py.
__all__ = ["Source", "app", "asyncio", "settings"]
