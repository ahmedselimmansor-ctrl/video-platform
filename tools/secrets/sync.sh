#!/usr/bin/env bash
#
# Sync Secret Manager values into the Kubernetes Secrets the manifests read.
#
# Terraform owns the secrets in Secret Manager; the deployment manifests
# reference Kubernetes Secrets. Something has to bridge the two, and this is
# that something. In a larger installation the External Secrets Operator does
# it continuously; this script does the same mapping in one pass, which is
# enough when secrets rotate on the order of months and keeps a cluster-wide
# controller out of the trust path.
#
# Values are never printed, never written to disk, and never passed as command
# arguments (which would put them in /proc for any process on the host to read).
# They go straight from `gcloud` into `kubectl` over a pipe.
set -euo pipefail

PROJECT_ID="${PROJECT_ID:-}"
ENVIRONMENT="${ENVIRONMENT:-prod}"
NAMESPACE="${NAMESPACE:-video-platform}"
DRY_RUN="${DRY_RUN:-false}"

if [[ -z "$PROJECT_ID" ]]; then
  echo "PROJECT_ID is required" >&2
  exit 2
fi

# k8s-secret-name : k8s-key : secret-manager-short-name
#
# The Secret Manager id is this short name with "-$ENVIRONMENT" appended, which
# is how the same script serves staging and production without a second copy.
MAPPINGS=(
  "video-platform-db:identity_url:video-platform-db-identity-url"
  "video-platform-db:video_url:video-platform-db-video-url"
  "video-platform-db:video_readonly_url:video-platform-db-video-readonly-url"
  "video-platform-db:upload_url:video-platform-db-upload-url"
  "video-platform-db:transcode_url:video-platform-db-transcode-url"
  "video-platform-db:engagement_url:video-platform-db-engagement-url"
  "video-platform-redis:url:video-platform-redis-url"
  "video-platform-signing-key:private_pem:video-platform-signing-key-private-pem"
  "video-platform-signing-key:public_pem:video-platform-signing-key-public-pem"
  "video-platform-cdn:signing_key:video-platform-cdn-signing-key"
)

fail=0

# Verify every source exists and has a version before touching the cluster.
# Applying a partial Secret is worse than applying none: the pods restart, come
# up against a key that is present but empty, and fail somewhere far from here.
echo "Checking Secret Manager sources in $PROJECT_ID ($ENVIRONMENT)..."
for mapping in "${MAPPINGS[@]}"; do
  IFS=: read -r _ _ short <<<"$mapping"
  sm_id="${short}-${ENVIRONMENT}"

  if ! gcloud secrets describe "$sm_id" --project "$PROJECT_ID" >/dev/null 2>&1; then
    echo "  MISSING secret:  $sm_id" >&2
    fail=1
    continue
  fi

  versions=$(gcloud secrets versions list "$sm_id" --project "$PROJECT_ID" \
    --filter='state=ENABLED' --format='value(name)' --limit=1 2>/dev/null || true)
  if [[ -z "$versions" ]]; then
    echo "  NO VERSION:      $sm_id  (created by Terraform, never populated)" >&2
    fail=1
    continue
  fi

  echo "  ok               $sm_id"
done

if (( fail )); then
  cat >&2 <<'MSG'

Refusing to sync: some sources are missing or empty.

The externally-supplied secrets are deliberately created without a value —
Terraform must not hold a token-signing key. Populate them with:

    tools/secrets/generate-keys.sh

MSG
  exit 1
fi

# Group the mappings by target Secret so each one is applied once, whole.
declare -A secret_names=()
for mapping in "${MAPPINGS[@]}"; do
  IFS=: read -r k8s_name _ _ <<<"$mapping"
  secret_names["$k8s_name"]=1
done

for k8s_name in "${!secret_names[@]}"; do
  # Multi-key Secrets are built from temporary FIFOs in a private directory:
  # kubectl can only read one /dev/stdin, and a FIFO has no backing storage, so
  # no value is ever written to disk. The directory is removed on exit.
  tmpdir=$(mktemp -d)
  chmod 700 "$tmpdir"
  trap 'rm -rf "$tmpdir"' EXIT

  args=()
  for mapping in "${MAPPINGS[@]}"; do
    IFS=: read -r name key short <<<"$mapping"
    [[ "$name" == "$k8s_name" ]] || continue

    path="$tmpdir/$key"
    mkfifo -m 600 "$path"
    gcloud secrets versions access latest \
      --secret "${short}-${ENVIRONMENT}" --project "$PROJECT_ID" >"$path" &
    args+=(--from-file="${key}=${path}")
  done

  if [[ "$DRY_RUN" == "true" ]]; then
    echo "would apply Secret/$k8s_name with ${#args[@]} key(s)"
    wait
    rm -rf "$tmpdir"
    trap - EXIT
    continue
  fi

  kubectl create secret generic "$k8s_name" \
    --namespace "$NAMESPACE" "${args[@]}" \
    --dry-run=client -o yaml | kubectl apply -f -

  wait
  rm -rf "$tmpdir"
  trap - EXIT
  echo "synced Secret/$k8s_name"
done

cat <<'MSG'

Done. Pods do not pick up a changed Secret until they restart:

    kubectl rollout restart deployment -n video-platform
MSG
