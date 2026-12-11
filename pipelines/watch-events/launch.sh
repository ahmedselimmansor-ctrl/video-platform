#!/usr/bin/env bash
#
# Launch (or update) the streaming watch-event pipeline on Dataflow.
#
# A streaming job runs until it is drained, so this is not something CI runs on
# every merge. It is run deliberately: once to start the job, and again with
# UPDATE=true when the pipeline code changes.
set -euo pipefail

PROJECT_ID="${PROJECT_ID:-}"
ENVIRONMENT="${ENVIRONMENT:-prod}"
REGION="${REGION:-us-central1}"
UPDATE="${UPDATE:-false}"

if [[ -z "$PROJECT_ID" ]]; then
  echo "PROJECT_ID is required" >&2
  exit 2
fi

DATASET="video_platform_analytics_${ENVIRONMENT}"
BUCKET="${PROJECT_ID}-dataflow-${ENVIRONMENT}"
SERVICE_ACCOUNT="video-platform-dataflow-${ENVIRONMENT}@${PROJECT_ID}.iam.gserviceaccount.com"
JOB_NAME="watch-events-${ENVIRONMENT}"

args=(
  --runner=DataflowRunner
  --project="$PROJECT_ID"
  --region="$REGION"
  --job_name="$JOB_NAME"
  --temp_location="gs://${BUCKET}/temp"
  --staging_location="gs://${BUCKET}/staging"
  --service_account_email="$SERVICE_ACCOUNT"

  --input_subscription="projects/${PROJECT_ID}/subscriptions/engagement-view-sub"
  --output_table="${PROJECT_ID}:${DATASET}.watch_events"
  --dead_letter_table="${PROJECT_ID}:${DATASET}.watch_events_dead_letter"

  # Workers get no external IP; egress goes through the NAT the network module
  # provisions. An external IP per worker would be both a cost and a needlessly
  # wide surface for a job that only talks to Google APIs.
  --no_use_public_ips
  --network="video-platform-${ENVIRONMENT}"
  --subnetwork="regions/${REGION}/subnetworks/video-platform-${ENVIRONMENT}"

  # Streaming Engine moves shuffle and state off the workers, which is what
  # makes autoscaling actually shed capacity when the backlog drains — without
  # it, scale-down is bounded by how much state each worker is holding.
  --enable_streaming_engine
  --autoscaling_algorithm=THROUGHPUT_BASED
  --max_num_workers=20
)

if [[ "$UPDATE" == "true" ]]; then
  # In-place update. Drains the running job's state into the new graph rather
  # than starting empty, so in-flight windows are not lost. Fails if the graph
  # changed incompatibly, which is the signal to drain and relaunch instead.
  args+=(--update)
fi

echo "Launching $JOB_NAME in $PROJECT_ID/$REGION (update=$UPDATE)"
exec python -m pipeline "${args[@]}"
