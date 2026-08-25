"""The BigQuery query behind the watch-quality signal.

Kept separate from watch_signals so the refresh logic can be tested without a
BigQuery client, and so the only place that knows the warehouse schema is this
file.
"""

from __future__ import annotations

import asyncio
import logging

logger = logging.getLogger("recommendation.warehouse")

#: Reads the rollup view, never watch_events directly. The view satisfies the
#: required partition filter once, so a caller cannot forget it and scan the
#: whole history — which on this table is the difference between cents and
#: hundreds of dollars per query.
QUERY = """
SELECT
  video_id,
  SAFE_DIVIDE(SUM(total_watch_seconds), SUM(sessions))  AS avg_watch_seconds,
  SAFE_DIVIDE(SUM(total_buffering_ms), SUM(sessions))   AS avg_rebuffer_ms
FROM `{dataset}.daily_video_stats`
WHERE day >= DATE_SUB(CURRENT_DATE(), INTERVAL @window_days DAY)
GROUP BY video_id
-- A video watched twice tells you nothing, and including it would let noise
-- outrank measurement.
HAVING SUM(sessions) >= @min_sessions
-- Bounded so a growing catalogue cannot grow the memory every replica holds.
-- Ordered by sessions so the cap drops the videos least likely to be ranked.
ORDER BY SUM(sessions) DESC
LIMIT @max_videos
"""


class BigQueryWatchStats:
    """Runs the query, off the event loop."""

    def __init__(
        self,
        client,
        dataset: str,
        *,
        window_days: int = 7,
        min_sessions: int = 5,
        max_videos: int = 200_000,
        timeout_seconds: float = 60.0,
    ) -> None:
        self._client = client
        self._dataset = dataset
        self._window_days = window_days
        self._min_sessions = min_sessions
        self._max_videos = max_videos
        self._timeout = timeout_seconds

    async def __call__(self) -> list[dict[str, object]]:
        # The BigQuery client is synchronous and a query takes seconds. Running
        # it inline would block the event loop for that whole time, stalling
        # every in-flight request in the process — on a service whose budget is
        # 200 milliseconds.
        return await asyncio.to_thread(self._run)

    def _run(self) -> list[dict[str, object]]:
        from google.cloud import bigquery

        job_config = bigquery.QueryJobConfig(
            query_parameters=[
                bigquery.ScalarQueryParameter("window_days", "INT64", self._window_days),
                bigquery.ScalarQueryParameter("min_sessions", "INT64", self._min_sessions),
                bigquery.ScalarQueryParameter("max_videos", "INT64", self._max_videos),
            ],
            # Refuses rather than bills when a query would read more than
            # expected — a schema change or a lost partition filter shows up as
            # a failed refresh instead of an invoice.
            maximum_bytes_billed=50 * 1024**3,
        )

        job = self._client.query(
            QUERY.format(dataset=self._dataset),
            job_config=job_config,
        )
        return [dict(row) for row in job.result(timeout=self._timeout)]
