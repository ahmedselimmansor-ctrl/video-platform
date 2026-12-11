# watch-events pipeline

Streams playback beacons from Pub/Sub into BigQuery.

```
engagement-service ──POST /v1/videos/{id}/view──> Bigtable counters
         │
         └── mirrors to Pub/Sub `engagement.view`
                     │
                     └── this job ──> BigQuery watch_events
                                  └─> BigQuery watch_events_dead_letter
```

## What it does, and what it deliberately does not

The publisher already emits field names that match the BigQuery schema, so this
job is validate-and-route rather than a mapping layer. Its real work is the
three things that cannot be done at either end:

- **Event time.** Pub/Sub stamps publish time. A beacon buffered on a phone for
  two minutes would land in the wrong partition, so the watermark follows the
  producer's clock instead.
- **Dedup.** engagement-service dedupes before publishing, but Pub/Sub can
  redeliver to *this* job, which nothing upstream can prevent. Scoped to a
  window, because remembering every event ID forever is not bounded state.
- **Rejection.** BigQuery has no way to reject a bad row without failing the
  batch it arrived in. Malformed events go to the dead-letter table, where a
  producer bug is a query rather than an investigation.

Unknown fields are dropped rather than forwarded: streaming inserts fail the
whole row on an unknown column, so passing one through would turn a harmless
producer rollout into total ingest failure.

## Running it

The table is created by Terraform, which owns the partitioning and clustering.
The job uses `CREATE_NEVER` — letting Beam create the table would silently
produce an unpartitioned one where every dashboard query scans all history.

```bash
PROJECT_ID=video-platform-prod ./launch.sh              # first launch
PROJECT_ID=video-platform-prod UPDATE=true ./launch.sh  # after a code change
```

`UPDATE=true` migrates the running job's state into the new graph rather than
starting empty. It fails if the graph changed incompatibly — that is the signal
to drain and relaunch, not to force it.

## Tests

```bash
pip install -e '.[dev]' && python -m pytest tests -q
```

The DoFn is tested directly rather than through a `TestPipeline`: everything
here is per-element logic, and a DirectRunner would add tens of seconds of
startup to assert the same things.
