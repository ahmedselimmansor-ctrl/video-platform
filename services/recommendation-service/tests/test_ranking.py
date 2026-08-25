from __future__ import annotations

from datetime import UTC, datetime, timedelta

from app.ranking import (
    Candidate,
    Source,
    ViewerContext,
    engagement_score,
    quality_score,
    rank,
    recency_score,
)

NOW = datetime(2026, 8, 24, 12, 0, 0, tzinfo=UTC)


def candidate(
    video_id: str,
    *,
    owner: str = "channel-1",
    age_hours: float = 1.0,
    likes: int = 100,
    dislikes: int = 5,
    views: int = 1000,
    duration_min: float = 10.0,
    source: Source = Source.TRENDING,
    category: str | None = None,
) -> Candidate:
    return Candidate(
        video_id=video_id,
        owner_id=owner,
        published_at=NOW - timedelta(hours=age_hours),
        source=source,
        view_count=views,
        like_count=likes,
        dislike_count=dislikes,
        duration_ms=int(duration_min * 60_000),
        category=category,
    )


def viewer(**kwargs: object) -> ViewerContext:
    return ViewerContext(user_id="user-1", **kwargs)  # type: ignore[arg-type]


class TestRecencyScore:
    def test_decays_by_half_every_half_life(self) -> None:
        fresh = recency_score(NOW, NOW)
        one_half_life = recency_score(NOW - timedelta(hours=48), NOW)
        two_half_lives = recency_score(NOW - timedelta(hours=96), NOW)

        assert fresh == 1.0
        assert abs(one_half_life - 0.5) < 0.001
        assert abs(two_half_lives - 0.25) < 0.001

    def test_future_timestamps_do_not_exceed_one(self) -> None:
        # Clock skew on a client or a scheduled publication should not produce
        # a score above the maximum and jump the queue.
        assert recency_score(NOW + timedelta(hours=5), NOW) == 1.0


class TestEngagementScore:
    def test_low_vote_counts_are_damped_toward_the_prior(self) -> None:
        barely_voted = candidate("a", likes=1, dislikes=0, views=10)
        well_liked = candidate("b", likes=50_000, dislikes=1_000, views=1_000_000)

        # A single like must not outrank a video with fifty thousand.
        assert engagement_score(well_liked) > engagement_score(barely_voted)

    def test_dislikes_lower_the_score(self) -> None:
        good = candidate("a", likes=1000, dislikes=10)
        bad = candidate("b", likes=1000, dislikes=5000)

        assert engagement_score(good) > engagement_score(bad)

    def test_views_contribute_sublinearly(self) -> None:
        small = engagement_score(candidate("a", views=1_000))
        large = engagement_score(candidate("b", views=1_000_000))
        huge = engagement_score(candidate("c", views=100_000_000))

        assert large > small
        # Diminishing returns: the jump from 1M to 100M must be far smaller
        # than from 1k to 1M, or one viral video dominates every feed.
        assert (huge - large) < (large - small)

    def test_handles_zero_votes(self) -> None:
        score = engagement_score(candidate("a", likes=0, dislikes=0, views=0))
        assert 0.0 <= score <= 1.0


class TestQualityScore:
    def test_penalises_extremes(self) -> None:
        assert quality_score(candidate("a", duration_min=0.2)) < quality_score(
            candidate("b", duration_min=10)
        )
        assert quality_score(candidate("c", duration_min=180)) < quality_score(
            candidate("d", duration_min=10)
        )

    def test_zero_duration_does_not_crash(self) -> None:
        # A video still transcoding has no duration yet.
        assert 0.0 <= quality_score(candidate("a", duration_min=0)) <= 1.0


class TestRank:
    def test_orders_by_score(self) -> None:
        candidates = [
            candidate("old", age_hours=200, likes=10, views=100),
            candidate("fresh-popular", age_hours=1, likes=5000, views=100_000),
        ]

        ranked = rank(candidates, viewer(), limit=10, now=NOW)

        assert ranked[0].video_id == "fresh-popular"

    def test_deduplicates(self) -> None:
        # Generators run independently and routinely surface the same video.
        candidates = [candidate("a"), candidate("a"), candidate("b")]

        ranked = rank(candidates, viewer(), limit=10, now=NOW)

        assert sorted(c.video_id for c in ranked) == ["a", "b"]

    def test_excludes_already_watched(self) -> None:
        candidates = [candidate("watched"), candidate("unwatched")]

        ranked = rank(
            candidates,
            viewer(watched_video_ids=frozenset({"watched"})),
            limit=10,
            now=NOW,
        )

        assert [c.video_id for c in ranked] == ["unwatched"]

    def test_continue_watching_survives_the_watched_filter(self) -> None:
        # The viewer already started this one; that is the reason to show it,
        # not a reason to hide it.
        resume = candidate("half-done", source=Source.CONTINUE_WATCHING)
        resume.progress_ms = 30_000

        ranked = rank(
            [resume, candidate("other")],
            viewer(watched_video_ids=frozenset({"half-done"})),
            limit=10,
            now=NOW,
        )

        assert ranked[0].video_id == "half-done"

    def test_subscribed_channels_get_an_affinity_boost(self) -> None:
        subscribed = candidate("sub", owner="followed-channel")
        stranger = candidate("stranger", owner="unknown-channel")

        ranked = rank(
            [stranger, subscribed],
            viewer(subscribed_channels=frozenset({"followed-channel"})),
            limit=10,
            now=NOW,
        )

        assert ranked[0].video_id == "sub"

    def test_caps_consecutive_videos_from_one_channel(self) -> None:
        # Nine videos from one creator is technically well-ranked and
        # practically useless.
        candidates = [
            candidate(f"prolific-{i}", owner="prolific", likes=10_000, views=1_000_000)
            for i in range(6)
        ] + [candidate("other-1", owner="other"), candidate("other-2", owner="other-2")]

        ranked = rank(candidates, viewer(), limit=8, now=NOW)

        run = 0
        longest = 0
        previous: str | None = None
        for item in ranked:
            run = run + 1 if item.owner_id == previous else 1
            previous = item.owner_id
            longest = max(longest, run)

        assert longest <= 2

    def test_deferred_candidates_are_not_dropped(self) -> None:
        candidates = [candidate(f"p-{i}", owner="prolific") for i in range(5)]
        candidates.append(candidate("other", owner="other"))

        ranked = rank(candidates, viewer(), limit=10, now=NOW)

        # Diversity should cost adjacency, not visibility.
        assert len(ranked) == 6

    def test_respects_the_limit(self) -> None:
        candidates = [candidate(f"v-{i}", owner=f"c-{i}") for i in range(50)]

        ranked = rank(candidates, viewer(), limit=10, now=NOW)

        assert len(ranked) == 10

    def test_empty_input_returns_empty(self) -> None:
        assert rank([], viewer(), limit=10, now=NOW) == []

    def test_score_breakdown_is_recorded(self) -> None:
        ranked = rank([candidate("a")], viewer(), limit=1, now=NOW)

        # "Why is this in my feed" gets asked constantly; reconstructing it
        # after the fact is far more painful than storing five floats.
        assert set(ranked[0].score_breakdown) == {
            "recency",
            "engagement",
            "affinity",
            "quality",
            "diversity",
        }
