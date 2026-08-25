"""Streaming watch-event pipeline: Pub/Sub -> BigQuery.

engagement-service mirrors every playback beacon onto `engagement.view`. This
job is what turns that stream into the analytics tables the creator dashboards
and recommendation-service read.

Deliberately thin. The publisher already emits field names that match the
BigQuery schema, so this is a validate-and-route job rather than a mapping
layer that has to be kept in step with a producer and a warehouse at once. The
work it does do is the work that cannot be done anywhere else: assigning event
time so late data lands in the right partition, dropping duplicates that
at-least-once delivery makes inevitable, and keeping malformed rows out of a
table that has no way to reject them.
"""

from __future__ import annotations

import argparse
import json
import logging
from collections.abc import Iterable
from typing import Any

import apache_beam as beam
from apache_beam.options.pipeline_options import (
    GoogleCloudOptions,
    PipelineOptions,
    SetupOptions,
    StandardOptions,
)
from apache_beam.transforms.window import FixedWindows

LOG = logging.getLogger(__name__)

# Rows that fail parsing or validation go here rather than being dropped. A
# silently discarded event is indistinguishable from one that was never sent,
# which makes a producer bug impossible to notice from the warehouse side.
DEAD_LETTER = "dead_letter"
PARSED = "parsed"

REQUIRED_FIELDS = ("event_id", "event_time", "video_id", "session_id")

# Only these reach BigQuery. An unexpected field from a newer producer is
# dropped rather than passed through: streaming inserts fail the whole row on an
# unknown column, so forwarding one would turn a harmless producer rollout into
# total ingest failure.
ALLOWED_FIELDS = frozenset(
    {
        "event_id",
        "event_time",
        "ingest_time",
        "user_id",
        "video_id",
        "session_id",
        "watch_ms",
        "position_ms",
        "rendition",
        "buffering_ms",
        "startup_ms",
        "device_type",
        "country",
        "referrer",
    }
)


class ParseWatchEvent(beam.DoFn):
    """Decode one Pub/Sub message into a BigQuery row."""

    def process(self, element: bytes, timestamp=beam.DoFn.TimestampParam) -> Iterable[Any]:
        raw = element
        try:
            payload = json.loads(element.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            yield beam.pvalue.TaggedOutput(
                DEAD_LETTER,
                {"payload": _safe_text(raw), "error": f"decode: {exc}"},
            )
            return

        if not isinstance(payload, dict):
            yield beam.pvalue.TaggedOutput(
                DEAD_LETTER, {"payload": _safe_text(raw), "error": "not a JSON object"}
            )
            return

        missing = [f for f in REQUIRED_FIELDS if not payload.get(f)]
        if missing:
            yield beam.pvalue.TaggedOutput(
                DEAD_LETTER,
                {"payload": _safe_text(raw), "error": f"missing: {','.join(missing)}"},
            )
            return

        row = {k: v for k, v in payload.items() if k in ALLOWED_FIELDS}

        # Pipeline arrival, distinct from the producer's event_time. The gap
        # between the two is the lateness measurement, and without recording it
        # here there is no way to tell a slow client from a backed-up pipeline.
        row["ingest_time"] = timestamp.to_rfc3339()

        yield beam.pvalue.TaggedOutput(PARSED, row)


def _safe_text(raw: bytes) -> str:
    """Bytes to a string that cannot itself break the dead-letter insert."""
    return raw[:4096].decode("utf-8", errors="replace")


class AssignEventTime(beam.DoFn):
    """Re-timestamp each element by the producer's event_time.

    Pub/Sub stamps messages with publish time. Windowing on that would put a
    beacon buffered on a phone for two minutes into the wrong window, so the
    watermark has to follow the producer's clock instead. Beam needs this as a
    separate step from parsing because a DoFn cannot both emit tagged outputs
    and re-timestamp them.
    """

    def process(self, row: dict) -> Iterable[Any]:
        from apache_beam.utils.timestamp import Timestamp

        try:
            ts = Timestamp.from_rfc3339(row["event_time"])
        except ValueError:
            # An unparseable timestamp on an otherwise valid row: keep the row,
            # fall back to arrival. Losing the event entirely would be worse
            # than recording it in a slightly wrong window.
            LOG.warning("unparseable event_time on %s", row.get("event_id"))
            yield row
            return
        yield beam.window.TimestampedValue(row, ts)


def dedupe_by_event_id(rows: beam.PCollection) -> beam.PCollection:
    """Collapse redeliveries within a window.

    engagement-service already dedupes before publishing, so this is the second
    line rather than the first — it catches Pub/Sub redelivering to *this* job,
    which no amount of care upstream can prevent. Scoped to a window because
    holding every event ID ever seen is not a bounded amount of state; a
    redelivery arriving more than an hour late is rare enough to accept.
    """
    return (
        rows
        | "KeyByEventID" >> beam.Map(lambda r: (r["event_id"], r))
        | "GroupByEventID" >> beam.GroupByKey()
        | "TakeFirst" >> beam.Map(lambda kv: next(iter(kv[1])))
    )


def run(argv: list[str] | None = None) -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--input_subscription",
        required=True,
        help="projects/PROJECT/subscriptions/engagement-view-sub",
    )
    parser.add_argument(
        "--output_table",
        required=True,
        help="PROJECT:DATASET.watch_events",
    )
    parser.add_argument(
        "--dead_letter_table",
        required=True,
        help="PROJECT:DATASET.watch_events_dead_letter",
    )
    parser.add_argument(
        "--window_seconds",
        type=int,
        default=60,
        help="Dedup window. Larger catches later redeliveries at the cost of state.",
    )
    known, pipeline_args = parser.parse_known_args(argv)

    options = PipelineOptions(pipeline_args)
    options.view_as(SetupOptions).save_main_session = True
    options.view_as(StandardOptions).streaming = True

    gcp = options.view_as(GoogleCloudOptions)
    if not gcp.job_name:
        gcp.job_name = "watch-events"

    with beam.Pipeline(options=options) as p:
        parsed = (
            p
            | "ReadPubSub"
            >> beam.io.ReadFromPubSub(subscription=known.input_subscription)
            | "Parse" >> beam.ParDo(ParseWatchEvent()).with_outputs(DEAD_LETTER, PARSED)
        )

        rows = (
            parsed[PARSED]
            | "AssignEventTime" >> beam.ParDo(AssignEventTime())
            | "Window" >> beam.WindowInto(FixedWindows(known.window_seconds))
        )

        deduped = dedupe_by_event_id(rows)

        _ = deduped | "WriteBigQuery" >> beam.io.WriteToBigQuery(
            known.output_table,
            # The table is created by Terraform, which owns the partitioning
            # and clustering. Letting Beam create it would silently produce an
            # unpartitioned table where every dashboard query scans all history.
            create_disposition=beam.io.BigQueryDisposition.CREATE_NEVER,
            write_disposition=beam.io.BigQueryDisposition.WRITE_APPEND,
            method=beam.io.WriteToBigQuery.Method.STREAMING_INSERTS,
            # Rows BigQuery itself rejects — a schema mismatch Terraform and the
            # producer disagree on — are retried forever by default, which turns
            # one bad row into a permanently stuck pipeline.
            insert_retry_strategy="RETRY_ON_TRANSIENT_ERROR",
        )

        _ = parsed[DEAD_LETTER] | "WriteDeadLetter" >> beam.io.WriteToBigQuery(
            known.dead_letter_table,
            create_disposition=beam.io.BigQueryDisposition.CREATE_NEVER,
            write_disposition=beam.io.BigQueryDisposition.WRITE_APPEND,
            method=beam.io.WriteToBigQuery.Method.STREAMING_INSERTS,
            insert_retry_strategy="RETRY_ON_TRANSIENT_ERROR",
        )


if __name__ == "__main__":
    logging.getLogger().setLevel(logging.INFO)
    run()
