"""Tests for the parse and validate stage.

The DoFn is exercised directly rather than through a TestPipeline. Everything
worth testing here is per-element logic, and a DirectRunner pipeline would add
tens of seconds of startup to assert the same things.
"""

import json

import apache_beam as beam
import pytest
from apache_beam.utils.timestamp import Timestamp

from pipeline import DEAD_LETTER, PARSED, ParseWatchEvent

INGEST = Timestamp.from_rfc3339("2026-08-25T10:00:00Z")


def run(payload: bytes):
    """Run one element through the DoFn, returning (parsed, dead_letter)."""
    outputs = list(ParseWatchEvent().process(payload, timestamp=INGEST))
    parsed = [o.value for o in outputs if o.tag == PARSED]
    dead = [o.value for o in outputs if o.tag == DEAD_LETTER]
    return parsed, dead


def valid_event(**overrides):
    event = {
        "event_id": "e-1",
        "event_time": "2026-08-25T09:59:58Z",
        "video_id": "v-1",
        "session_id": "s-1",
        "watch_ms": 5000,
        "position_ms": 12500,
    }
    event.update(overrides)
    return json.dumps(event).encode()


def test_valid_event_is_parsed():
    parsed, dead = run(valid_event())

    assert not dead
    assert len(parsed) == 1
    assert parsed[0]["event_id"] == "e-1"


def test_ingest_time_is_stamped_from_the_pipeline_not_the_payload():
    # The producer's clock decides the partition; the pipeline's clock is what
    # makes lateness measurable. A producer must not be able to set it.
    parsed, _ = run(valid_event(ingest_time="1999-01-01T00:00:00Z"))

    assert parsed[0]["ingest_time"] == INGEST.to_rfc3339()


def test_unknown_fields_are_dropped():
    # A newer producer adding a field must not break ingest: BigQuery streaming
    # inserts reject the whole row on an unknown column.
    parsed, dead = run(valid_event(some_new_field="surprise"))

    assert not dead
    assert "some_new_field" not in parsed[0]


@pytest.mark.parametrize("field", ["event_id", "event_time", "video_id", "session_id"])
def test_missing_required_field_goes_to_dead_letter(field):
    payload = json.loads(valid_event())
    del payload[field]

    parsed, dead = run(json.dumps(payload).encode())

    assert not parsed
    assert field in dead[0]["error"]


def test_empty_required_field_is_treated_as_missing():
    # "" is what a client sends when it has nothing, and it would otherwise
    # produce a row keyed on the empty string.
    parsed, dead = run(valid_event(video_id=""))

    assert not parsed
    assert "video_id" in dead[0]["error"]


def test_malformed_json_goes_to_dead_letter():
    parsed, dead = run(b"{not json")

    assert not parsed
    assert "decode" in dead[0]["error"]


def test_non_object_payload_goes_to_dead_letter():
    parsed, dead = run(b'["a list"]')

    assert not parsed
    assert "JSON object" in dead[0]["error"]


def test_invalid_utf8_does_not_crash_the_worker():
    # One undecodable message must not take down the bundle and stall the
    # subscription behind it.
    parsed, dead = run(b"\xff\xfe\x00garbage")

    assert not parsed
    assert dead[0]["payload"]  # replaced, not raised


def test_dead_letter_payload_is_truncated():
    parsed, dead = run(b"x" * 10_000)

    assert not parsed
    assert len(dead[0]["payload"]) <= 4096


def test_anonymous_event_has_no_user_id():
    parsed, _ = run(valid_event())

    assert "user_id" not in parsed[0]


def test_tagged_outputs_are_used_so_nothing_is_silently_dropped():
    # Guards the contract the pipeline relies on: every element leaves the DoFn
    # on exactly one tagged output.
    for payload in (valid_event(), b"{bad", b"[]"):
        outputs = list(ParseWatchEvent().process(payload, timestamp=INGEST))
        assert len(outputs) == 1
        assert isinstance(outputs[0], beam.pvalue.TaggedOutput)
