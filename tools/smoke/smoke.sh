#!/usr/bin/env bash
#
# End-to-end smoke test.
#
# Starts the Go services against the local dependency plane and drives the real
# HTTP paths the API gateway calls. This exists because unit tests cannot catch
# a service that never registered a route: the gateway would simply 503 in
# production, and every test would still be green.
#
#   make infra-up && tools/smoke/smoke.sh

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

PG_DSN="${PG_DSN:-postgres://video_platform:video_platform@localhost:5432/video_platform_engagement}"
USER_ID="${USER_ID:-11111111-1111-4111-8111-111111111111}"
OTHER_USER="${OTHER_USER:-22222222-2222-4222-8222-222222222222}"
CHANNEL_ID="${CHANNEL_ID:-33333333-3333-4333-8333-333333333333}"

# Fresh per run unless pinned explicitly. Reusing a video ID lets a previous
# run's counters leak into this run's assertions, and the failure then looks
# like a counting bug rather than a test-isolation bug — which is exactly the
# hour this cost the first time.
VIDEO_ID="${VIDEO_ID:-$(cat /proc/sys/kernel/random/uuid)}"

UPLOAD_PORT=18083
ENGAGEMENT_PORT=18085
FEED_PORT=18086

PIDS=()
PASS=0
FAIL=0

cleanup() {
  for pid in "${PIDS[@]:-}"; do
    kill "$pid" 2>/dev/null || true
  done
  wait 2>/dev/null || true
}
trap cleanup EXIT

log()  { printf '\n\033[1m==> %s\033[0m\n' "$*"; }
pass() { printf '  \033[32m✓\033[0m %s\n' "$*"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31m✗\033[0m %s\n' "$*"; FAIL=$((FAIL + 1)); }

# check <description> <expected-status> <curl args...>
check() {
  local description="$1" expected="$2"; shift 2
  local status
  status=$(curl -s -o /tmp/smoke-body -w '%{http_code}' "$@" || echo 000)

  if [ "$status" = "$expected" ]; then
    pass "$description"
  else
    fail "$description (expected $expected, got $status)"
    sed -n '1,4p' /tmp/smoke-body 2>/dev/null | sed 's/^/      /'
  fi
}

# body_has <description> <jq-ish substring>
body_has() {
  if grep -q "$2" /tmp/smoke-body 2>/dev/null; then
    pass "$1"
  else
    fail "$1 (response: $(head -c 200 /tmp/smoke-body))"
  fi
}

wait_for() {
  local url="$1" name="$2"
  for _ in $(seq 1 50); do
    if curl -sf "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.2
  done
  echo "timed out waiting for $name at $url" >&2
  return 1
}

# ---------------------------------------------------------------- migrations

log "Preparing the database"

# The point is to exercise the real migration SQL against real Postgres.
# Whether psql happens to be installed on the host is beside the point, so
# locally it runs inside the compose container; in CI, where Postgres is a
# service container and psql is on PATH, it runs directly.
psql_run() {
  if [ "${SMOKE_PSQL_MODE:-compose}" = "direct" ]; then
    psql "$PG_DSN" -v ON_ERROR_STOP=1 -q "$@"
  else
    docker compose -f deploy/docker-compose.yml exec -T postgres \
      psql -U video_platform -d video_platform_engagement -v ON_ERROR_STOP=1 -q "$@"
  fi
}

psql_run -c 'DROP TABLE IF EXISTS comments CASCADE' >/dev/null
psql_run < services/engagement-service/migrations/001_comments.sql >/dev/null
pass "comment migrations applied to real Postgres"

# Re-applying must be a no-op. A migration that only works on an empty database
# fails a retried deploy, which is the worst moment to discover it.
psql_run < services/engagement-service/migrations/001_comments.sql >/dev/null
pass "migrations are idempotent on re-apply"

# ------------------------------------------------------------------- startup

log "Building services"

# Compile to real binaries rather than using `go run`.
#
# `go run` execs the compiled binary as a grandchild, so killing the job leaves
# the server running and holding its port. The next run then silently talks to
# the previous run's process, inherits its accumulated state, and reports
# failures that have nothing to do with the current code.
BIN=$(mktemp -d)
trap 'cleanup; rm -rf "$BIN"' EXIT

for svc in upload-service engagement-service feed-service; do
  ( cd "services/$svc" && go build -o "$BIN/$svc" ./cmd/server )
done
pass "services compiled"

log "Starting services"

HTTP_PORT=$UPLOAD_PORT GRPC_PORT=19083 LOG_LEVEL=warn \
  "$BIN/upload-service" >/tmp/smoke-upload.log 2>&1 &
PIDS+=($!)

HTTP_PORT=$ENGAGEMENT_PORT GRPC_PORT=19085 LOG_LEVEL=warn \
  DATABASE_URL="$PG_DSN" \
  "$BIN/engagement-service" >/tmp/smoke-engagement.log 2>&1 &
PIDS+=($!)

HTTP_PORT=$FEED_PORT GRPC_PORT=19086 LOG_LEVEL=warn \
  FEED_FANOUT_THRESHOLD=1000 \
  "$BIN/feed-service" >/tmp/smoke-feed.log 2>&1 &
PIDS+=($!)

wait_for "http://localhost:$UPLOAD_PORT/readyz" upload-service
wait_for "http://localhost:$ENGAGEMENT_PORT/readyz" engagement-service
wait_for "http://localhost:$FEED_PORT/readyz" feed-service
pass "all three services reported ready"

# The gateway sets these after verifying a token; they are stripped from any
# inbound request, so sending them directly is exactly what the mesh does.
AUTH=(-H "X-User-Id: $USER_ID" -H "X-User-Roles: creator")
JSON=(-H 'Content-Type: application/json')

# --------------------------------------------------------------------- upload

log "Upload: session creation and idempotency"

IDEM="smoke-$(date +%s)-$RANDOM"
check "POST /v1/uploads creates a session" 201 \
  -X POST "http://localhost:$UPLOAD_PORT/v1/uploads" \
  "${AUTH[@]}" "${JSON[@]}" -H "Idempotency-Key: $IDEM" \
  -d '{"filename":"clip.mp4","content_type":"video/mp4","size_bytes":52428800}'

SESSION_ID=$(sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p' /tmp/smoke-body)
body_has "response carries a resumable upload URL" '"upload_url"'

check "replaying the Idempotency-Key returns the same session" 201 \
  -X POST "http://localhost:$UPLOAD_PORT/v1/uploads" \
  "${AUTH[@]}" "${JSON[@]}" -H "Idempotency-Key: $IDEM" \
  -d '{"filename":"clip.mp4","content_type":"video/mp4","size_bytes":52428800}'

REPLAY_ID=$(sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p' /tmp/smoke-body)
if [ -n "$SESSION_ID" ] && [ "$SESSION_ID" = "$REPLAY_ID" ]; then
  pass "the replayed session ID is identical"
else
  fail "idempotency returned a different session ($SESSION_ID vs $REPLAY_ID)"
fi

check "an unsupported content type is rejected" 415 \
  -X POST "http://localhost:$UPLOAD_PORT/v1/uploads" \
  "${AUTH[@]}" "${JSON[@]}" -H "Idempotency-Key: $IDEM-zip" \
  -d '{"filename":"x.zip","content_type":"application/zip","size_bytes":1024000}'

check "an anonymous upload is rejected" 401 \
  -X POST "http://localhost:$UPLOAD_PORT/v1/uploads" \
  "${JSON[@]}" -H "Idempotency-Key: $IDEM-anon" \
  -d '{"filename":"clip.mp4","content_type":"video/mp4","size_bytes":1024000}'

# ----------------------------------------------------------------- engagement

log "Engagement: counters, reactions, telemetry"

check "GET counters on an unseen video returns zeroes" 200 \
  "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/counters"
body_has "counters payload is well-formed" '"viewCount":0'

check "PUT reaction records a like" 200 \
  -X PUT "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/reaction" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"reaction":"like"}'
body_has "the like is reflected immediately" '"likeCount":1'

check "re-liking is idempotent" 200 \
  -X PUT "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/reaction" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"reaction":"like"}'
body_has "the count did not double" '"likeCount":1'

check "switching to dislike moves the count" 200 \
  -X PUT "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/reaction" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"reaction":"dislike"}'
body_has "likes went back to zero" '"likeCount":0'
body_has "dislikes went to one" '"dislikeCount":1'

check "an invalid reaction is rejected" 422 \
  -X PUT "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/reaction" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"reaction":"love"}'

EVENT_ID="ev-$(date +%s)-$RANDOM"
check "POST view accepts a beacon" 202 \
  -X POST "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/view" \
  "${AUTH[@]}" "${JSON[@]}" \
  -d "{\"eventId\":\"$EVENT_ID\",\"sessionId\":\"s1\",\"watchMs\":15000,\"rendition\":\"720p\"}"
body_has "the beacon counted as a view" '"accepted":true'

check "replaying the same event ID is deduplicated" 202 \
  -X POST "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/view" \
  "${AUTH[@]}" "${JSON[@]}" \
  -d "{\"eventId\":\"$EVENT_ID\",\"sessionId\":\"s1\",\"watchMs\":15000,\"rendition\":\"720p\"}"
body_has "the redelivery was not counted" '"accepted":false'

check "GET counters shows exactly one view" 200 \
  "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/counters"
body_has "view count is 1, not 2" '"viewCount":1'

check "PUT progress checkpoints the position" 200 \
  -X PUT "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/progress" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"positionMs":95000,"durationMs":100000}'
body_has "95% watched is marked complete" '"completed":true'

check "GET /v1/me/history returns the watch" 200 \
  "http://localhost:$ENGAGEMENT_PORT/v1/me/history?limit=10" "${AUTH[@]}"
body_has "history contains the video" "$VIDEO_ID"

# ------------------------------------------------------------------- comments

log "Comments (real Postgres)"

check "POST a top-level comment" 201 \
  -X POST "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/comments" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"body":"First comment from the smoke test"}'
COMMENT_ID=$(sed -n 's/.*"commentId":"\([^"]*\)".*/\1/p' /tmp/smoke-body)
body_has "the comment body came back" 'First comment'

check "POST a reply" 201 \
  -X POST "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/comments" \
  -H "X-User-Id: $OTHER_USER" "${JSON[@]}" \
  -d "{\"body\":\"A reply\",\"parentId\":\"$COMMENT_ID\"}"
REPLY_ID=$(sed -n 's/.*"commentId":"\([^"]*\)".*/\1/p' /tmp/smoke-body)

check "replying to a reply is rejected" 422 \
  -X POST "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/comments" \
  "${AUTH[@]}" "${JSON[@]}" \
  -d "{\"body\":\"Too deep\",\"parentId\":\"$REPLY_ID\"}"

check "an empty comment is rejected" 422 \
  -X POST "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/comments" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"body":"   \n  "}'

check "GET comments lists the thread" 200 \
  "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/comments?limit=10"
body_has "the top-level comment is listed" 'First comment'
body_has "the reply count was incremented" '"replyCount":1'

check "GET replies lists the reply" 200 \
  "http://localhost:$ENGAGEMENT_PORT/v1/comments/$COMMENT_ID/replies?limit=10"
body_has "the reply is listed" 'A reply'

check "another user cannot edit the comment" 403 \
  -X PATCH "http://localhost:$ENGAGEMENT_PORT/v1/comments/$COMMENT_ID" \
  -H "X-User-Id: $OTHER_USER" "${JSON[@]}" -d '{"body":"hijacked"}'

check "the author can edit inside the window" 200 \
  -X PATCH "http://localhost:$ENGAGEMENT_PORT/v1/comments/$COMMENT_ID" \
  "${AUTH[@]}" "${JSON[@]}" -d '{"body":"Edited comment"}'
body_has "the edit was applied" 'Edited comment'

check "a malformed cursor is reported, not ignored" 400 \
  "http://localhost:$ENGAGEMENT_PORT/v1/videos/$VIDEO_ID/comments?cursor=!!!not-base64!!!"

check "the author can delete" 204 \
  -X DELETE "http://localhost:$ENGAGEMENT_PORT/v1/comments/$COMMENT_ID" "${AUTH[@]}"

# ----------------------------------------------------------------------- feed

log "Feed: subscriptions and fan-out"

check "POST subscribe" 200 \
  -X POST "http://localhost:$FEED_PORT/v1/channels/$CHANNEL_ID/subscribe" "${AUTH[@]}"
body_has "subscriber count is 1" '"subscriberCount":1'

check "GET viewer context lists the subscription" 200 \
  "http://localhost:$FEED_PORT/v1/users/$USER_ID/context" "${AUTH[@]}"
body_has "the channel is in the context" "$CHANNEL_ID"

check "POST fanout distributes an upload" 200 \
  -X POST "http://localhost:$FEED_PORT/v1/fanout" "${JSON[@]}" \
  -d "{\"videoId\":\"$VIDEO_ID\",\"ownerId\":\"$CHANNEL_ID\",\"title\":\"Smoke test upload\"}"
body_has "one subscriber was written" '"subscribersWritten":1'
body_has "write fan-out was used below the threshold" '"usedReadFanout":false'

check "GET home feed returns the upload" 200 \
  "http://localhost:$FEED_PORT/v1/feed/home?limit=10" "${AUTH[@]}"
body_has "the fanned-out video is in the feed" "$VIDEO_ID"

check "GET subscription feed returns the upload" 200 \
  "http://localhost:$FEED_PORT/v1/feed/subscriptions?limit=10" "${AUTH[@]}"
body_has "the video is in the subscription feed" "$VIDEO_ID"

check "an anonymous home feed falls back to trending" 200 \
  "http://localhost:$FEED_PORT/v1/feed/home?limit=10"

check "DELETE unsubscribe" 200 \
  -X DELETE "http://localhost:$FEED_PORT/v1/channels/$CHANNEL_ID/subscribe" "${AUTH[@]}"
body_has "subscriber count is back to 0" '"subscriberCount":0'

# --------------------------------------------------------------------- health

log "Health endpoints"
for port in $UPLOAD_PORT $ENGAGEMENT_PORT $FEED_PORT; do
  check "GET /healthz on :$port" 200 "http://localhost:$port/healthz"
  check "GET /readyz on :$port" 200 "http://localhost:$port/readyz"
done

# -------------------------------------------------------------------- summary

printf '\n\033[1m%s\033[0m\n' "────────────────────────────────"
printf '  passed: \033[32m%d\033[0m\n' "$PASS"
if [ "$FAIL" -gt 0 ]; then
  printf '  failed: \033[31m%d\033[0m\n\n' "$FAIL"
  echo "Service logs: /tmp/smoke-{upload,engagement,feed}.log"
  exit 1
fi
printf '  failed: 0\n\n'
