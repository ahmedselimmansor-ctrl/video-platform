from __future__ import annotations

import pytest

from app.main import _to_tsquery


def test_single_term_is_prefix_matched() -> None:
    # Prefix matching is what makes results update as the user types.
    assert _to_tsquery("kotlin") == "kotlin:*"


def test_multiple_terms_are_anded() -> None:
    # A search for two words should return videos containing both, not either.
    assert _to_tsquery("kotlin coroutines") == "kotlin & coroutines:*"


@pytest.mark.parametrize(
    "raw",
    [
        "c++ tutorial",
        "what's new?",
        "rust & go",
        "a | b",
        "!negation",
        "colon:operator",
        "star*",
        "(parens)",
        "'quotes'",
    ],
)
def test_punctuation_never_produces_invalid_syntax(raw: str) -> None:
    """to_tsquery raises on malformed syntax, so a user typing "c++ tutorial"
    would get a 500 rather than results if operators were passed through."""
    result = _to_tsquery(raw)

    assert not any(op in result.replace(":*", "").replace(" & ", "") for op in "|!():*")
    assert result  # something survived


def test_punctuation_only_input_returns_empty() -> None:
    # An empty tsquery is an error in Postgres, so the caller short-circuits.
    for raw in ["!!!", "???", "   ", "&|!"]:
        assert _to_tsquery(raw) == ""


def test_unicode_terms_survive() -> None:
    # \w is Unicode-aware, so non-Latin scripts must not be stripped to nothing.
    assert _to_tsquery("قناة") == "قناة:*"
    assert _to_tsquery("日本語 動画") == "日本語 & 動画:*"


def test_extra_whitespace_is_collapsed() -> None:
    assert _to_tsquery("  kotlin    coroutines  ") == "kotlin & coroutines:*"
