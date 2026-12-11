# search-service

Full-text search over the video catalogue.

## Where the schema lives

The `search_vector` column and its GIN index are **not** defined here. They are
a Flyway migration on video-service:

    services/jvm/video-service/src/main/resources/db/migration/V2__search_index.sql

That is deliberate. video-service owns the `videos` table, and a migration that
alters a table belonging to another service is the kind of thing that works
right up until two services try to change the same column in the same release.
The owner runs the migration; this service reads the result.

Concretely, it means search-service connects to the **video database** with a
read-only role — `DATABASE_URL` points at `video_platform_video`, not a database of its
own — and issues no DDL at all.

## Why Postgres full-text rather than a search cluster

At this scale `tsvector` with a GIN index answers in single-digit milliseconds,
and it removes an entire stateful system from the platform along with its
replication, its reindexing, and its tendency to drift out of sync with the
source of truth.

What that costs is ranking sophistication: no learned relevance, no semantic
similarity, no typo tolerance beyond trigram matching. `SEARCH_BACKEND` exists
as the seam for moving to Vertex AI Vector Search when relevance starts to
matter more than having one fewer thing to operate.

## Running it

```bash
make infra-up
cd services/search-service && uvicorn app.main:app --port 8088 --reload
```

Tests do not need a database — the query-building logic is pure:

```bash
python -m pytest tests -q
```
