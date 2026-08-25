"""Measured watch quality, from the BigQuery analytics tables.

`quality_score` in ranking.py guesses completion from duration alone, because
duration is all the serving path has. The analytics pipeline actually measures
it: engagement-service mirrors every playback beacon onto `engagement.view`, a
Dataflow job lands them in `watch_events`, and `daily_video_stats` rolls them
up. This turns that measurement into a signal the ranker can use.

BigQuery is never on the request path. A query planner that can take thirty
seconds has no business behind a 200ms budget, so the query runs on an interval
in the background and the request path reads an in-memory dict. The refresh is
shared through Redis, so N replicas cost one query rather than N, and a
restarting pod warms from the cache instead of ranking blind until its first
refresh completes.
"""

from __future__ import annotations

import asyncio
import json
import logging
from dataclasses import dataclass

logger = logging.getLogger("recommendation.watch_signals")

#: Redis key holding the shared snapshot.
CACHE_KEY = "reco:watch_signals:v1"


@dataclass(frozen=True, slots=True)
class VideoSignal:
    """What the warehouse measured for one video.

    Deliberately no duration and no completion rate. Duration belongs to the
    video catalogue, not to a watch event, and the serving path already has it
    on every candidate — so carrying it through BigQuery would mean maintaining
    a second copy that can disagree with the first. Completion is derived at
    scoring time instead.
    """

    #: Mean seconds watched per session.
    avg_watch_seconds: float
    #: Rebuffering milliseconds per session. A video that stalls is a bad
    #: recommendation however good the content is.
    rebuffer_ms: float

    def completion_rate(self, duration_ms: int) -> float:
        """Fraction of the video an average session watched.

        Clamped to 1. Rewatching pushes the mean above the duration, and
        rewarding that would let a five-second clip on loop outrank everything
        else in the feed.
        """
        if duration_ms <= 0:
            return 0.0
        return min(self.avg_watch_seconds / (duration_ms / 1000.0), 1.0)


class WatchSignals:
    """A snapshot of measured watch quality, refreshed in the background."""

    def __init__(self) -> None:
        self._signals: dict[str, VideoSignal] = {}

    def get(self, video_id: str) -> VideoSignal | None:
        """Returns the measurement, or None when there is none.

        None is not zero. A video published an hour ago has no measurement, and
        scoring it as if it had measured badly would keep every new upload out
        of the feed — which would stop it ever accumulating the data that would
        let it in. Callers fall back to the duration heuristic.
        """
        return self._signals.get(video_id)

    def replace(self, signals: dict[str, VideoSignal]) -> None:
        # Atomic swap. The read path never sees a half-built map, so it needs no
        # lock and costs nothing on the request path.
        self._signals = signals

    def __len__(self) -> int:
        return len(self._signals)


def parse_rows(rows: list[dict[str, object]]) -> dict[str, VideoSignal]:
    """Turns query rows into signals, skipping anything unusable."""
    signals: dict[str, VideoSignal] = {}
    for row in rows:
        video_id = row.get("video_id")
        if not isinstance(video_id, str) or not video_id:
            continue

        signals[video_id] = VideoSignal(
            avg_watch_seconds=max(_as_float(row.get("avg_watch_seconds")), 0.0),
            rebuffer_ms=max(_as_float(row.get("avg_rebuffer_ms")), 0.0),
        )
    return signals


def _as_float(value: object) -> float:
    if isinstance(value, (int, float)):
        return float(value)
    return 0.0


def encode(signals: dict[str, VideoSignal]) -> str:
    return json.dumps(
        {k: [v.avg_watch_seconds, v.rebuffer_ms] for k, v in signals.items()},
        separators=(",", ":"),
    )


def decode(payload: str) -> dict[str, VideoSignal]:
    raw = json.loads(payload)
    if not isinstance(raw, dict):
        raise ValueError("cached watch signals are not an object")
    return {
        video_id: VideoSignal(avg_watch_seconds=float(pair[0]), rebuffer_ms=float(pair[1]))
        for video_id, pair in raw.items()
        if isinstance(pair, list) and len(pair) == 2
    }


class SignalRefresher:
    """Keeps a WatchSignals snapshot current.

    Every failure path here ends in "keep serving the last snapshot". A stale
    quality signal ranks slightly worse; no quality signal at all would drop
    every candidate back to the duration heuristic mid-flight, and a failing
    warehouse must not be able to change what the feed looks like.
    """

    def __init__(
        self,
        signals: WatchSignals,
        *,
        query_rows,
        redis=None,
        interval_seconds: float = 900.0,
        cache_ttl_seconds: int = 1800,
    ) -> None:
        self._signals = signals
        self._query_rows = query_rows
        self._redis = redis
        self._interval = interval_seconds
        self._cache_ttl = cache_ttl_seconds

    async def warm(self) -> bool:
        """Loads the shared cache, so a restart does not rank blind.

        Returns whether anything was loaded.
        """
        if self._redis is None:
            return False
        try:
            payload = await self._redis.get(CACHE_KEY)
            if not payload:
                return False
            loaded = decode(payload if isinstance(payload, str) else payload.decode())
            self._signals.replace(loaded)
            logger.info("warmed %d watch signals from cache", len(loaded))
            return True
        except Exception as exc:  # a bad cache must not stop startup
            logger.warning("could not warm watch signals from cache: %s", exc)
            return False

    async def refresh_once(self) -> bool:
        """Queries the warehouse and swaps in the result."""
        try:
            rows = await self._query_rows()
        except Exception as exc:  # see the class docstring
            logger.warning("watch signal refresh failed, keeping the last snapshot: %s", exc)
            return False

        parsed = parse_rows(rows)
        if not parsed:
            # An empty result is far more likely to be a broken query or an
            # empty partition than a platform on which nobody watched anything.
            # Replacing a good snapshot with nothing would silently disable the
            # signal.
            logger.warning("watch signal query returned no usable rows, keeping the last snapshot")
            return False

        self._signals.replace(parsed)
        logger.info("refreshed %d watch signals", len(parsed))

        if self._redis is not None:
            try:
                await self._redis.set(CACHE_KEY, encode(parsed), ex=self._cache_ttl)
            except Exception as exc:
                logger.warning("could not cache watch signals: %s", exc)
        return True

    async def run(self) -> None:
        """Refreshes forever, on the interval."""
        await self.warm()
        while True:
            await self.refresh_once()
            try:
                await asyncio.sleep(self._interval)
            except asyncio.CancelledError:
                logger.info("watch signal refresher stopping")
                raise
