"""Candidate generation.

Each generator answers a different question — "what did people I follow post",
"what is popular", "what did I not finish" — and they run concurrently because
none of them depends on another. A generator that fails contributes nothing
rather than failing the request: a feed missing one source is still a feed.
"""

from __future__ import annotations

import asyncio
import logging
from datetime import UTC, datetime

import httpx
from tenacity import retry, retry_if_exception_type, stop_after_attempt, wait_exponential_jitter

from app.ranking import Candidate, Source, ViewerContext

logger = logging.getLogger("recommendation.candidates")

#: Matches the policy in services/pkg/retry: full jitter, few attempts, and only
#: for failures a retry could plausibly fix. Retrying a 404 cannot change the
#: answer and just burns budget.
_retry = retry(
    stop=stop_after_attempt(2),
    wait=wait_exponential_jitter(initial=0.02, max=0.1),
    retry=retry_if_exception_type((httpx.TimeoutException, httpx.ConnectError)),
    reraise=True,
)


class CandidateGenerator:
    def __init__(
        self,
        http: httpx.AsyncClient,
        video_service_url: str,
        engagement_service_url: str,
        feed_service_url: str,
    ) -> None:
        self._http = http
        self._video_url = video_service_url.rstrip("/")
        self._engagement_url = engagement_service_url.rstrip("/")
        self._feed_url = feed_service_url.rstrip("/")

    async def for_viewer(
        self, user_id: str, country: str, pool_size: int
    ) -> tuple[ViewerContext, list[Candidate], bool]:
        """Builds the viewer context and the candidate pool concurrently.

        `return_exceptions=True` is the whole point: one dead generator must not
        take the feed down with it.
        """
        per_source = max(pool_size // 4, 10)

        results = await asyncio.gather(
            self._viewer_context(user_id, country),
            self._subscriptions(user_id, per_source),
            self._continue_watching(user_id, per_source),
            self._trending(country, per_source),
            return_exceptions=True,
        )

        context_result, *candidate_results = results
        degraded = any(isinstance(r, BaseException) for r in results)

        if isinstance(context_result, BaseException):
            logger.warning("viewer context unavailable: %s", context_result)
            viewer = ViewerContext(user_id=user_id, country=country)
        else:
            viewer = context_result

        candidates: list[Candidate] = []
        for result in candidate_results:
            if isinstance(result, BaseException):
                logger.warning("candidate source failed: %s", result)
                continue
            candidates.extend(result)

        return viewer, candidates, degraded

    async def trending(self, country: str, pool_size: int) -> tuple[list[Candidate], bool]:
        """Anonymous fallback. Trending is cached upstream and is the last
        source standing when everything else is unavailable."""
        try:
            return await self._trending(country, pool_size), False
        except (httpx.HTTPError, ValueError) as exc:
            logger.warning("trending unavailable: %s", exc)
            return [], True

    @_retry
    async def _viewer_context(self, user_id: str, country: str) -> ViewerContext:
        response = await self._http.get(
            f"{self._feed_url}/v1/users/{user_id}/context",
            headers={"x-user-id": user_id},
        )
        response.raise_for_status()
        payload = response.json()

        return ViewerContext(
            user_id=user_id,
            subscribed_channels=frozenset(payload.get("subscribedChannels", [])),
            watched_video_ids=frozenset(payload.get("recentlyWatched", [])),
            preferred_categories=tuple(payload.get("preferredCategories", [])),
            country=country,
        )

    @_retry
    async def _subscriptions(self, user_id: str, limit: int) -> list[Candidate]:
        response = await self._http.get(
            f"{self._feed_url}/v1/feed/subscriptions",
            params={"limit": limit},
            headers={"x-user-id": user_id},
        )
        response.raise_for_status()
        items = response.json().get("items", [])
        return [_to_candidate(item, Source.SUBSCRIPTION) for item in items]

    @_retry
    async def _continue_watching(self, user_id: str, limit: int) -> list[Candidate]:
        response = await self._http.get(
            f"{self._engagement_url}/v1/me/history",
            params={"limit": limit, "incomplete": "true"},
            headers={"x-user-id": user_id},
        )
        response.raise_for_status()

        candidates: list[Candidate] = []
        for item in response.json().get("items", []):
            if item.get("completed"):
                continue
            # Under a minute in is not "continuing" — it is a video the viewer
            # opened and abandoned, and offering to resume it is annoying.
            if int(item.get("positionMs", 0)) < 60_000:
                continue

            candidate = _to_candidate(item, Source.CONTINUE_WATCHING)
            candidate.progress_ms = int(item.get("positionMs", 0))
            candidates.append(candidate)
        return candidates

    @_retry
    async def _trending(self, country: str, limit: int) -> list[Candidate]:
        response = await self._http.get(
            f"{self._feed_url}/v1/trending",
            params={"country": country, "limit": limit},
        )
        response.raise_for_status()
        return [_to_candidate(item, Source.TRENDING) for item in response.json().get("items", [])]


def _to_candidate(item: dict[str, object], source: Source) -> Candidate:
    return Candidate(
        video_id=str(item.get("videoId", "")),
        owner_id=str(item.get("ownerId", "")),
        published_at=_parse_time(item.get("publishedAt")),
        source=source,
        title=str(item.get("title", "") or ""),
        thumbnail_url=str(item["thumbnailUrl"]) if item.get("thumbnailUrl") else None,
        view_count=int(item.get("viewCount", 0) or 0),
        like_count=int(item.get("likeCount", 0) or 0),
        dislike_count=int(item.get("dislikeCount", 0) or 0),
        duration_ms=int(item.get("durationMs", 0) or 0),
        category=str(item["category"]) if item.get("category") else None,
    )


def _parse_time(value: object) -> datetime:
    """Falls back to now for a missing or unparseable timestamp.

    A bad timestamp should cost one candidate its recency score, not fail the
    whole feed.
    """
    if isinstance(value, str):
        try:
            return datetime.fromisoformat(value.replace("Z", "+00:00"))
        except ValueError:
            pass
    return datetime.now(UTC)
