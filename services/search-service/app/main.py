"""search-service: full-text video and channel search.

Postgres full-text search rather than a separate search cluster. At this scale
`tsvector` with a GIN index answers in single-digit milliseconds, and it removes
an entire stateful system — plus its replication, its reindexing, and its
divergence from the source of truth — from the platform. The trade is ranking
sophistication, which is why `SEARCH_BACKEND` exists as a seam for moving to
Vertex AI Vector Search when semantic relevance starts to matter more than
operational simplicity.
"""

from __future__ import annotations

import logging
import re
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from typing import Annotated, Any

import asyncpg
from fastapi import FastAPI, Query, Request
from fastapi.responses import JSONResponse
from pydantic_settings import BaseSettings

from app.schema import ApiModel

logger = logging.getLogger("search")


class Settings(BaseSettings):
    http_port: int = 8088
    env: str = "dev"
    database_url: str = "postgresql://video_platform:video_platform@localhost:5432/video_platform_video"
    #: Bounded pool: exceeding it fails fast rather than queueing past the
    #: caller's deadline.
    db_min_conns: int = 2
    db_max_conns: int = 10
    statement_timeout_ms: int = 500


settings = Settings()


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncIterator[None]:
    app.state.pool = await asyncpg.create_pool(
        settings.database_url,
        min_size=settings.db_min_conns,
        max_size=settings.db_max_conns,
        command_timeout=settings.statement_timeout_ms / 1000,
        # A server-side statement timeout is the backstop: a pathological query
        # gets killed by Postgres even if the client has already given up.
        server_settings={"statement_timeout": str(settings.statement_timeout_ms)},
    )
    try:
        yield
    finally:
        await app.state.pool.close()


app = FastAPI(
    title="Video Platform search service",
    version="1.0.0",
    lifespan=lifespan,
    docs_url=None if settings.env == "prod" else "/docs",
)


class SearchHit(ApiModel):
    video_id: str
    owner_id: str
    title: str
    thumbnail_url: str | None
    duration_ms: int | None
    published_at: str | None
    rank: float


class SearchResponse(ApiModel):
    query: str
    items: list[SearchHit]
    next_cursor: str | None = None


@app.get("/v1/search", response_model=SearchResponse)
async def search(
    request: Request,
    q: Annotated[str, Query(min_length=1, max_length=200)],
    limit: Annotated[int, Query(ge=1, le=50)] = 20,
    offset: Annotated[int, Query(ge=0, le=1000)] = 0,
) -> SearchResponse:
    """Full-text search over public, ready videos.

    Deep paging is capped at 1000 rather than unbounded: nobody reaches page 50
    of a search, and an uncapped offset is a cheap way to make Postgres sort the
    entire result set on every request.
    """
    pool: asyncpg.Pool = request.app.state.pool

    tsquery = _to_tsquery(q)
    if not tsquery:
        return SearchResponse(query=q, items=[])

    rows = await pool.fetch(
        """
        SELECT video_id, owner_id, title, thumbnail_url, duration_ms, published_at,
               ts_rank_cd(search_vector, query, 32) AS rank
          FROM videos, to_tsquery('english', $1) AS query
         WHERE search_vector @@ query
           AND status = 'ready'
           AND visibility = 'public'
           AND deleted_at IS NULL
         ORDER BY rank DESC, published_at DESC
         LIMIT $2 OFFSET $3
        """,
        tsquery,
        limit + 1,
        offset,
    )

    has_more = len(rows) > limit
    page = rows[:limit]

    return SearchResponse(
        query=q,
        items=[
            SearchHit(
                video_id=str(row["video_id"]),
                owner_id=str(row["owner_id"]),
                title=row["title"],
                thumbnail_url=row["thumbnail_url"],
                duration_ms=row["duration_ms"],
                published_at=row["published_at"].isoformat() if row["published_at"] else None,
                rank=float(row["rank"]),
            )
            for row in page
        ],
        next_cursor=str(offset + limit) if has_more else None,
    )


#: Anything that is not a letter, digit, or space. Stripped rather than escaped
#: because tsquery operators (&, |, !, :, *) in user input are almost always an
#: accident, and a query that errors is worse than one that ignores punctuation.
_UNSAFE = re.compile(r"[^\w\s]", re.UNICODE)


def _to_tsquery(raw: str) -> str:
    """Turns free text into a safe `to_tsquery` expression.

    The parameter is still bound, so this is not the injection defence — that is
    asyncpg's job. This exists because `to_tsquery` raises on malformed syntax,
    and a user typing "c++ tutorial" should get results, not a 500.
    """
    cleaned = _UNSAFE.sub(" ", raw).strip()
    terms = [t for t in cleaned.split() if t]
    if not terms:
        return ""

    # Prefix-match the final term so results update as the user types, and AND
    # the rest: a search for two words should return videos containing both.
    prefixed = [*terms[:-1], f"{terms[-1]}:*"]
    return " & ".join(prefixed)


@app.get("/healthz")
async def healthz() -> dict[str, str]:
    return {"status": "ok"}


@app.get("/readyz")
async def readyz(request: Request) -> JSONResponse:
    pool: asyncpg.Pool | None = getattr(request.app.state, "pool", None)
    if pool is None:
        return JSONResponse({"status": "not_ready"}, status_code=503)

    try:
        await pool.fetchval("SELECT 1")
    except (asyncpg.PostgresError, OSError) as exc:
        # Search has no useful degraded mode — without the database there are no
        # results to return — so this correctly reports unready.
        logger.warning("readiness check failed: %s", exc)
        return JSONResponse(
            {"status": "not_ready", "checks": {"postgres": "error"}}, status_code=503
        )

    return JSONResponse({"status": "ready", "checks": {"postgres": "ok"}})


def _unused() -> Any:  # pragma: no cover
    return None
