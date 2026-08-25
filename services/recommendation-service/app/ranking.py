"""Candidate generation and ranking for the home feed.

The pipeline is the standard two-stage shape: cheap generators produce a few
hundred candidates from different sources, then one scoring pass orders them.
Splitting it this way is what keeps the cost bounded — scoring every video in
the catalogue for every request is not a thing that can be made fast.
"""

from __future__ import annotations

import math
from dataclasses import dataclass, field
from datetime import UTC, datetime
from enum import StrEnum
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    # Type-only: scoring stays a pure function of its inputs, with no runtime
    # dependency on the warehouse plumbing.
    from app.watch_signals import VideoSignal, WatchSignals


class Source(StrEnum):
    """Why a candidate was generated. Surfaced in the UI and used offline to
    measure which generators actually produce watched videos."""

    SUBSCRIPTION = "subscription"
    TRENDING = "trending"
    SIMILAR_TO_WATCHED = "similar_to_watched"
    CONTINUE_WATCHING = "continue_watching"
    NEW_CREATOR = "new_creator"


@dataclass(slots=True)
class Candidate:
    video_id: str
    owner_id: str
    published_at: datetime
    source: Source
    # Carried through from the generators rather than looked up again. The
    # upstreams already return these on every item, and dropping them would
    # mean the caller had to re-fetch metadata this service has already read —
    # an extra hop on the feed's critical path to recover data it threw away.
    title: str = ""
    thumbnail_url: str | None = None
    view_count: int = 0
    like_count: int = 0
    dislike_count: int = 0
    duration_ms: int = 0
    category: str | None = None
    #: Resume point, set only for CONTINUE_WATCHING.
    progress_ms: int | None = None
    #: Populated by the scorer.
    score: float = 0.0
    score_breakdown: dict[str, float] = field(default_factory=dict)


@dataclass(slots=True)
class ViewerContext:
    user_id: str
    subscribed_channels: frozenset[str] = frozenset()
    watched_video_ids: frozenset[str] = frozenset()
    preferred_categories: tuple[str, ...] = ()
    country: str = "US"


# Weights are deliberately explicit rather than learned here: this is the
# fallback ranker that runs when the model server is unavailable, and it has to
# be inspectable and debuggable at 3am.
WEIGHTS = {
    "recency": 0.30,
    "engagement": 0.25,
    "affinity": 0.25,
    "quality": 0.15,
    "diversity": 0.05,
}

#: Half-life of the recency term. Two days means a video is still competitive
#: for about a week, which matches how long a typical upload keeps earning
#: watch time before it stops being "new".
RECENCY_HALF_LIFE_HOURS = 48.0


def recency_score(published_at: datetime, now: datetime) -> float:
    """Exponential decay, in [0, 1].

    Exponential rather than linear because interest in a new video drops off
    sharply and then flattens; a linear decay would keep week-old videos
    unrealistically high and then cut them off abruptly.
    """
    age_hours = max((now - published_at).total_seconds() / 3600.0, 0.0)
    return 0.5 ** (age_hours / RECENCY_HALF_LIFE_HOURS)


def engagement_score(candidate: Candidate) -> float:
    """Like ratio, damped by how few votes there are.

    A 1-like/0-dislike video is not better than a 50k-like/1k-dislike video, but
    a raw ratio says it is. The prior pulls low-vote items toward neutral until
    they have earned an opinion.
    """
    likes = max(candidate.like_count, 0)
    dislikes = max(candidate.dislike_count, 0)
    votes = likes + dislikes

    prior_weight = 20.0
    prior_mean = 0.7
    ratio = (likes + prior_weight * prior_mean) / (votes + prior_weight)

    # Views alone should contribute something, but sub-linearly: a video with
    # 10x the views is not 10x more worth recommending.
    view_signal = math.log1p(max(candidate.view_count, 0)) / math.log1p(1_000_000)
    return 0.7 * ratio + 0.3 * min(view_signal, 1.0)


def affinity_score(candidate: Candidate, viewer: ViewerContext) -> float:
    """How well the candidate matches what this viewer has shown interest in."""
    score = 0.0
    if candidate.owner_id in viewer.subscribed_channels:
        score += 0.6
    if candidate.category and candidate.category in viewer.preferred_categories:
        score += 0.4
    return min(score, 1.0)


def quality_score(candidate: Candidate, signal: VideoSignal | None = None) -> float:
    """How well this video actually holds a viewer.

    When the warehouse has measured it, that measurement wins: completion rate
    is the thing the duration heuristic below is a proxy for, and a proxy should
    not outvote the quantity it stands in for. Rebuffering is subtracted
    separately — a video that stalls is a bad recommendation however good the
    content is, and completion alone would not catch it because viewers who
    sit through the stalls still register as having watched.

    Without a measurement it falls back to the heuristic. That case is not an
    error: a video published an hour ago has no data, and scoring it as though
    it had measured badly would keep every new upload out of the feed — which
    would stop it ever accumulating the data that would let it in.
    """
    if signal is not None:
        completion = signal.completion_rate(candidate.duration_ms)
        # Half a second of stall per session costs about a tenth of the score;
        # five seconds costs the full penalty. Capped so one bad night of CDN
        # data cannot bury a video permanently.
        rebuffer_penalty = min(signal.rebuffer_ms / 5_000.0, 0.2)
        return max(completion - rebuffer_penalty, 0.05)

    minutes = candidate.duration_ms / 60_000.0
    if minutes <= 0:
        return 0.5
    if minutes < 0.5:
        return 0.4
    if minutes < 2:
        return 0.8
    if minutes <= 25:
        return 1.0
    if minutes <= 60:
        return 0.8
    return 0.6


def score_candidate(
    candidate: Candidate,
    viewer: ViewerContext,
    now: datetime,
    signals: WatchSignals | None = None,
) -> Candidate:
    """Scores one candidate and records the breakdown.

    The breakdown is kept because "why is this video in my feed" is a question
    that gets asked constantly, and reconstructing it after the fact from
    weights and inputs is far more painful than storing five floats.
    """
    breakdown = {
        "recency": recency_score(candidate.published_at, now),
        "engagement": engagement_score(candidate),
        "affinity": affinity_score(candidate, viewer),
        "quality": quality_score(
            candidate, signals.get(candidate.video_id) if signals is not None else None
        ),
        "diversity": 0.0,
    }

    candidate.score_breakdown = breakdown
    candidate.score = sum(WEIGHTS[k] * v for k, v in breakdown.items())

    # Half-watched videos are the strongest signal there is: the viewer already
    # chose this one and was interrupted. Nothing else in the feed competes.
    if candidate.source is Source.CONTINUE_WATCHING:
        candidate.score += 0.5

    return candidate


#: Maximum consecutive videos from one channel. A feed that is nine videos from
#: the same creator is technically well-ranked and practically useless.
MAX_CONSECUTIVE_PER_CHANNEL = 2


def rank(
    candidates: list[Candidate],
    viewer: ViewerContext,
    limit: int,
    now: datetime | None = None,
    signals: WatchSignals | None = None,
) -> list[Candidate]:
    """Scores, deduplicates, and diversifies.

    Order matters: dedupe before scoring (no point paying for a duplicate), and
    diversify after scoring (diversity is a constraint on the final ordering,
    not a term that can be weighed against relevance).
    """
    now = now or datetime.now(UTC)

    seen: set[str] = set()
    unique: list[Candidate] = []
    for candidate in candidates:
        if candidate.video_id in seen:
            continue
        # Already-watched videos are excluded unless we are explicitly offering
        # to resume them.
        if (
            candidate.video_id in viewer.watched_video_ids
            and candidate.source is not Source.CONTINUE_WATCHING
        ):
            continue
        seen.add(candidate.video_id)
        unique.append(candidate)

    scored = [score_candidate(c, viewer, now, signals) for c in unique]
    scored.sort(key=lambda c: c.score, reverse=True)

    return _diversify(scored, limit)


def _diversify(scored: list[Candidate], limit: int) -> list[Candidate]:
    """Greedy re-ordering that caps consecutive videos from one channel.

    At each position, take the highest-scoring candidate that would not extend
    the current run past the cap. A skipped candidate stays in the pool and is
    picked up as soon as the run is broken, so a prolific creator loses
    adjacency, not visibility.
    """
    remaining = list(scored)
    result: list[Candidate] = []
    run_owner: str | None = None
    run_length = 0

    while remaining and len(result) < limit:
        chosen_index: int | None = None
        for index, candidate in enumerate(remaining):
            if candidate.owner_id == run_owner and run_length >= MAX_CONSECUTIVE_PER_CHANNEL:
                continue
            chosen_index = index
            break

        if chosen_index is None:
            # Everything left belongs to the channel already occupying the run.
            # Extending it beats returning a short page — the cap exists to
            # interleave other creators, and there are none left to interleave.
            chosen_index = 0
            run_owner, run_length = None, 0

        chosen = remaining.pop(chosen_index)
        if chosen.owner_id == run_owner:
            run_length += 1
        else:
            run_owner, run_length = chosen.owner_id, 1
        result.append(chosen)

    return result
