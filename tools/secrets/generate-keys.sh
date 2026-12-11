#!/usr/bin/env bash
#
# Generate and upload the secrets Terraform deliberately does not hold.
#
# Terraform creates these three as empty containers. Passing the values through
# a Terraform variable would write a token-signing key into the state file,
# which is a GCS object with a far wider read audience than a key that can mint
# credentials for any account on the platform should ever have.
#
# Run this once per environment before the first deploy, and again on rotation.
# Key material exists only in a private tmpfs-backed directory that is shredded
# on exit — including on failure.
set -euo pipefail

PROJECT_ID="${PROJECT_ID:-}"
ENVIRONMENT="${ENVIRONMENT:-prod}"
FORCE="${FORCE:-false}"

if [[ -z "$PROJECT_ID" ]]; then
  echo "PROJECT_ID is required" >&2
  exit 2
fi

# Prefer /dev/shm so the private key never touches a physical disk. Falls back
# to a normal temp dir where that is not available, in which case the shred on
# exit is doing real work rather than being belt-and-braces.
tmpdir=$(mktemp -d "${XDG_RUNTIME_DIR:-/dev/shm}/video-platform-keys.XXXXXX" 2>/dev/null) \
  || tmpdir=$(mktemp -d)
chmod 700 "$tmpdir"
cleanup() {
  find "$tmpdir" -type f -exec shred -u {} + 2>/dev/null || true
  rm -rf "$tmpdir"
}
trap cleanup EXIT INT TERM

add_version() {
  local short="$1" file="$2"
  local sm_id="${short}-${ENVIRONMENT}"

  if ! gcloud secrets describe "$sm_id" --project "$PROJECT_ID" >/dev/null 2>&1; then
    echo "  secret $sm_id does not exist — run 'terraform apply' first" >&2
    return 1
  fi

  local existing
  existing=$(gcloud secrets versions list "$sm_id" --project "$PROJECT_ID" \
    --filter='state=ENABLED' --format='value(name)' --limit=1 2>/dev/null || true)

  if [[ -n "$existing" && "$FORCE" != "true" ]]; then
    echo "  skip  $sm_id (version $existing already enabled; FORCE=true to rotate)"
    return 0
  fi

  gcloud secrets versions add "$sm_id" --project "$PROJECT_ID" --data-file="$file" \
    --format='value(name)' | sed "s|^|  added $sm_id version |"
}

echo "Generating RS256 token signing keypair..."
# 2048 is the floor for RS256 and what every JWT library validates against;
# 4096 doubles verification cost on a path the gateway runs per request.
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 \
  -out "$tmpdir/private.pem" 2>/dev/null
openssl rsa -in "$tmpdir/private.pem" -pubout -out "$tmpdir/public.pem" 2>/dev/null
chmod 600 "$tmpdir/private.pem" "$tmpdir/public.pem"

add_version video-platform-signing-key-private-pem "$tmpdir/private.pem"
add_version video-platform-signing-key-public-pem "$tmpdir/public.pem"

echo "Generating Media CDN URL signing key..."
# Media CDN signed requests use a 16-byte key, base64url-encoded without
# padding. Any other length is rejected when the keyset is created, with an
# error that does not mention the length.
openssl rand 16 | basenc --base64url | tr -d '=' | tr -d '\n' > "$tmpdir/cdn.key"
chmod 600 "$tmpdir/cdn.key"

add_version video-platform-cdn-signing-key "$tmpdir/cdn.key"

cat <<MSG

Done. Next:

  1. Register the CDN key with the edge cache keyset. It is gated behind a
     variable so that the first apply — when this secret is still empty —
     does not fail:

         terraform apply -var 'cdn_signing_key_version=1'

  2. Push the values into the cluster:

         PROJECT_ID=$PROJECT_ID ENVIRONMENT=$ENVIRONMENT tools/secrets/sync.sh

Rotating the signing key invalidates every access token issued under it.
Refresh tokens survive, so clients recover on their next refresh rather than
being logged out — but they recover over the refresh window, not instantly.
MSG
