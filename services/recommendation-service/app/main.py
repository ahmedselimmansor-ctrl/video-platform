"""recommendation-service: candidate generation and ranking for the home feed.

The service is deliberately degradable. Every upstream call has a deadline and a
fallback, because a feed is a suggestion: a slow personalised feed is worse than
a fast generic one, and an empty page is worse than either.
"""

from __future__ import annotations

import asyncio
import logging
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager, suppress
from datetime import UTC, datetime
from typing import Annotated

import httpx
from fastapi import FastAPI, Header, HTTPException, Query, Request
from fastapi.responses import JSONResponse
from pydantic import Field
from pydantic_settings import BaseSettings

from app.candidates import CandidateGenerator
from app.ranking import Candidate, Source, ViewerContext, rank
from app.schema import ApiModel
from app.watch_signals import SignalRefresher, WatchSignals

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

    #: Measured watch quality, from the analytics warehouse. Off by default:
    #: local runs and tests have no BigQuery, and the ranker falls back to its
    #: duration heuristic rather than the service refusing to start.
    watch_signals_enabled: bool = False
    #: Fully-qualified dataset, e.g. video-platform-prod.video_platform_analytics_prod
    watch_signals_dataset: str = ""
    #: Refresh interval. The data is a daily rollup, so refreshing faster buys
    #: nothing and costs a query.
    watch_signals_refresh_seconds: float = 900.0
    watch_signals_window_days: int = 7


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
    app.state.watch_signals = WatchSignals()
    app.state.signal_task = None
    app.state.redis = None

    if settings.watch_signals_enabled and settings.watch_signals_dataset:
        app.state.redis, refresher = _build_refresher(app.state.watch_signals)
        # Background, never awaited on a request. BigQuery takes seconds and
        # this service answers in 200ms.
        app.state.signal_task = asyncio.create_task(refresher.run())
    else:
        logger.info("watch signals disabled, ranking falls back to the duration heuristic")

    try:
        yield
    finally:
        if app.state.signal_task is not None:
            app.state.signal_task.cancel()
            # Awaited so the task actually finishes before the loop closes;
            # cancel() only requests it.
            with suppress(asyncio.CancelledError):
                await app.state.signal_task
        if app.state.redis is not None:
            await app.state.redis.aclose()
        await app.state.http.aclose()


def _build_refresher(signals: WatchSignals) -> tuple[object, SignalRefresher]:
    """Wires the warehouse query and the shared cache.

    Imported here rather than at module scope so the BigQuery and Redis clients
    are only constructed when the feature is on — a local run without
    credentials must not pay for them, or fail on them.
    """
    import redis.asyncio as redis_asyncio
    from google.cloud import bigquery

    from app.warehouse import BigQueryWatchStats

    client = redis_asyncio.from_url(settings.redis_url, decode_responses=True)
    query = BigQueryWatchStats(
        bigquery.Client(),
        settings.watch_signals_dataset,
        window_days=settings.watch_signals_window_days,
    )
    logger.info("watch signals enabled", extra={"dataset": settings.watch_signals_dataset})

    return client, SignalRefresher(
        signals,
        query_rows=query,
        redis=client,
        interval_seconds=settings.watch_signals_refresh_seconds,
    )


app = FastAPI(
    title="Video Platform recommendation service",
    version="1.0.0",
    lifespan=lifespan,
    docs_url=None if settings.env == "prod" else "/docs",
)


class FeedItem(ApiModel):
    video_id: str
    owner_id: str
    published_at: datetime
    reason: str
    score: float
    # Enough to render a card without a second call. The field names match the
    # VideoSummary every other feed endpoint returns, so a client does not have
    # to special-case where its items came from.
    title: str = ""
    thumbnail_url: str | None = None
    duration_ms: int | None = None
    view_count: int | None = None
    progress_ms: int | None = None
    #: Only exposed outside production; useful when explaining a ranking.
    score_breakdown: dict[str, float] | None = None


class FeedResponse(ApiModel):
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

    ranked = rank(candidates, viewer, limit=limit, signals=request.app.state.watch_signals)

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
        title=candidate.title,
        thumbnail_url=candidate.thumbnail_url,
        # 0 means "not reported" on the way in, and would mean "a zero-length
        # video" on the way out. Null says neither.
        duration_ms=candidate.duration_ms or None,
        view_count=candidate.view_count or None,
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
            "type": f"https://api.video-platform.app/errors/{_slug(exc.status_code)}",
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
