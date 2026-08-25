"""Tests for the measured watch-quality signal.

The refresher's failure paths are the point. Every one of them has to end in
"keep serving the last snapshot" — a failing warehouse must not be able to
change what the feed looks like.
"""

from __future__ import annotations

from datetime import UTC, datetime

import pytest

from app.ranking import Candidate, Source, quality_score
from app.watch_signals import (
    SignalRefresher,
    VideoSignal,
    WatchSignals,
    decode,
    encode,
    parse_rows,
)


def candidate(duration_ms: int = 600_000) -> Candidate:
    return Candidate(
        video_id="v-1",
        owner_id="u-1",
        published_at=datetime(2026, 8, 25, tzinfo=UTC),
        source=Source.TRENDING,
        duration_ms=duration_ms,
    )


class TestCompletionRate:
    def test_half_watched_is_half(self):
        signal = VideoSignal(avg_watch_seconds=300.0, rebuffer_ms=0.0)
        assert signal.completion_rate(600_000) == pytest.approx(0.5)

    def test_rewatching_is_clamped_not_rewarded(self):
        # Without the clamp a five-second clip on loop outranks everything.
        signal = VideoSignal(avg_watch_seconds=60.0, rebuffer_ms=0.0)
        assert signal.completion_rate(5_000) == 1.0

    def test_unknown_duration_is_zero_not_a_crash(self):
        signal = VideoSignal(avg_watch_seconds=30.0, rebuffer_ms=0.0)
        assert signal.completion_rate(0) == 0.0


class TestQualityScore:
    def test_measurement_beats_the_heuristic(self):
        # A 10-minute video scores 1.0 on the duration heuristic. Measured at
        # 20% completion it must not.
        assert quality_score(candidate()) == 1.0

        measured = quality_score(candidate(), VideoSignal(120.0, 0.0))
        assert measured == pytest.approx(0.2)

    def test_no_measurement_falls_back_rather_than_penalising(self):
        # The cold start. A video published an hour ago has no data, and
        # scoring it as if it measured badly would keep every new upload out of
        # the feed — and so stop it ever gathering the data to get in.
        assert quality_score(candidate(), None) == 1.0

    def test_rebuffering_is_penalised_on_top_of_completion(self):
        clean = quality_score(candidate(), VideoSignal(600.0, 0.0))
        stalling = quality_score(candidate(), VideoSignal(600.0, 5_000.0))
        assert stalling < clean

    def test_the_rebuffer_penalty_is_capped(self):
        # One bad night of CDN data must not bury a video permanently.
        catastrophic = quality_score(candidate(), VideoSignal(600.0, 10_000_000.0))
        assert catastrophic == pytest.approx(0.8)

    def test_score_never_reaches_zero(self):
        # Zero would make the video unrankable rather than merely unpromoted.
        assert quality_score(candidate(), VideoSignal(0.0, 10_000_000.0)) == 0.05


class TestParseRows:
    def test_skips_rows_without_a_video_id(self):
        rows = [{"avg_watch_seconds": 10.0}, {"video_id": "", "avg_watch_seconds": 10.0}]
        assert parse_rows(rows) == {}

    def test_negatives_are_floored(self):
        # SAFE_DIVIDE returns NULL, not a negative, but a schema change could.
        signals = parse_rows([{"video_id": "v", "avg_watch_seconds": -5, "avg_rebuffer_ms": -1}])
        assert signals["v"].avg_watch_seconds == 0.0
        assert signals["v"].rebuffer_ms == 0.0

    def test_null_columns_become_zero(self):
        signals = parse_rows([{"video_id": "v", "avg_watch_seconds": None}])
        assert signals["v"].avg_watch_seconds == 0.0


def test_encode_decode_round_trip():
    original = {"a": VideoSignal(12.5, 300.0), "b": VideoSignal(0.0, 0.0)}
    assert decode(encode(original)) == original


class FakeRedis:
    def __init__(self, value: str | None = None, fail: bool = False):
        self.value = value
        self.fail = fail
        self.sets: list[str] = []

    async def get(self, _key):
        if self.fail:
            raise ConnectionError("redis down")
        return self.value

    async def set(self, _key, value, ex=None):
        if self.fail:
            raise ConnectionError("redis down")
        self.sets.append(value)


class TestRefresher:
    @staticmethod
    def refresher(signals, rows=None, error=None, redis=None):
        async def query():
            if error is not None:
                raise error
            return rows or []

        return SignalRefresher(signals, query_rows=query, redis=redis)

    async def test_a_successful_refresh_swaps_in_the_result(self):
        signals = WatchSignals()
        rows = [{"video_id": "v", "avg_watch_seconds": 30.0, "avg_rebuffer_ms": 0.0}]

        assert await self.refresher(signals, rows=rows).refresh_once() is True
        assert len(signals) == 1

    async def test_a_query_failure_keeps_the_last_snapshot(self):
        signals = WatchSignals()
        signals.replace({"old": VideoSignal(10.0, 0.0)})

        refresher = self.refresher(signals, error=RuntimeError("bigquery down"))
        assert await refresher.refresh_once() is False
        assert signals.get("old") is not None

    async def test_an_empty_result_keeps_the_last_snapshot(self):
        # Far more likely a broken query or an empty partition than a platform
        # on which nobody watched anything. Replacing a good snapshot with
        # nothing would silently disable the signal.
        signals = WatchSignals()
        signals.replace({"old": VideoSignal(10.0, 0.0)})

        assert await self.refresher(signals, rows=[]).refresh_once() is False
        assert signals.get("old") is not None

    async def test_a_refresh_writes_through_to_the_shared_cache(self):
        redis = FakeRedis()
        rows = [{"video_id": "v", "avg_watch_seconds": 30.0}]

        await self.refresher(WatchSignals(), rows=rows, redis=redis).refresh_once()
        assert len(redis.sets) == 1

    async def test_a_cache_write_failure_does_not_fail_the_refresh(self):
        signals = WatchSignals()
        rows = [{"video_id": "v", "avg_watch_seconds": 30.0}]

        refresher = self.refresher(signals, rows=rows, redis=FakeRedis(fail=True))
        assert await refresher.refresh_once() is True
        assert len(signals) == 1

    async def test_warming_loads_the_shared_cache(self):
        # A restarting pod must not rank blind until its first query returns.
        signals = WatchSignals()
        cached = encode({"v": VideoSignal(42.0, 1.0)})

        assert await self.refresher(signals, redis=FakeRedis(cached)).warm() is True
        assert signals.get("v").avg_watch_seconds == 42.0

    async def test_a_corrupt_cache_does_not_stop_startup(self):
        signals = WatchSignals()

        assert await self.refresher(signals, redis=FakeRedis("{not json")).warm() is False
        assert len(signals) == 0

    async def test_warming_without_redis_is_a_no_op(self):
        assert await self.refresher(WatchSignals()).warm() is False
