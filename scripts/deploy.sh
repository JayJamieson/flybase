#!/usr/bin/env bash
#
# deploy.sh — build & push the tenant image, then redeploy the control plane
# (ingress app) pinned to that freshly-built image.
#
# This is the operator-facing "ship a new platform version" step. It does NOT
# touch running tenants: existing tenants keep their current image until they
# are upgraded in place with `flybase upgrade <name>` / `pbctl upgrade <name>`,
# or recreated. New tenants launch on the image this script pins.
#
# Flow:
#   1. fly deploy --build-only --push  -> builds+pushes the tenant image
#   2. parse the resulting registry.fly.io/... reference from flyctl's output
#   3. stage it as the TENANT_IMAGE secret on the control plane
#   4. fly deploy the control plane so it launches new tenants on that image
#
# Usage:
#   scripts/deploy.sh
#
# Config via env (defaults match docs/deployment.md):
#   ORG          Fly org slug (default: value of $FLY_ORG, else "personal")
#   TENANT_APP   holding app for the tenant image (default: pb-tenant-image)
#   CP_APP       control-plane app name          (default: pbplatform)
#   SKIP_CP      if set to 1, only build+push the image and print the ref
#                (skips the control-plane deploy)
#
# Requires: flyctl on PATH and authenticated (`fly auth login`).
set -euo pipefail

ORG="${ORG:-${FLY_ORG:-personal}}"
TENANT_APP="${TENANT_APP:-pb-tenant-image}"
CP_APP="${CP_APP:-pbplatform}"
SKIP_CP="${SKIP_CP:-0}"

# Resolve repo root from this script's location so it runs from anywhere.
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

TENANT_TOML="deploy/tenant/fly.toml"
TENANT_DOCKERFILE="deploy/tenant/Dockerfile"
CP_TOML="deploy/ingress/fly.toml"
CP_DOCKERFILE="deploy/ingress/Dockerfile"

die() { echo "error: $*" >&2; exit 1; }

command -v fly >/dev/null 2>&1 || die "flyctl not found on PATH (install it and run 'fly auth login')"
fly auth whoami >/dev/null 2>&1 || die "not logged in to Fly (run 'fly auth login')"
[ -f "$TENANT_DOCKERFILE" ] || die "run from the repo (missing $TENANT_DOCKERFILE)"

echo "==> Building & pushing tenant image (app=$TENANT_APP, org=$ORG)"
BUILD_LOG="$(mktemp)"
trap 'rm -f "$BUILD_LOG"' EXIT

# Build from the repo root so the Docker context includes go.mod and
# ./cmd/tenant-supervisor. --build-only --push publishes to the app's registry
# without running it. Tee so the operator sees progress and we can parse the ref.
fly deploy . \
  --config "$TENANT_TOML" \
  --dockerfile "$TENANT_DOCKERFILE" \
  --build-only --push \
  -a "$TENANT_APP" \
  2>&1 | tee "$BUILD_LOG"

# flyctl prints the pushed reference as e.g.
#   image: registry.fly.io/pb-tenant-image:deployment-01HXYZ...
# Grab every registry.fly.io/<app>(:tag|@sha256:...) token and take the last,
# which is the final pushed image. Strip any trailing punctuation flyctl adds.
IMAGE="$(grep -oE "registry\.fly\.io/${TENANT_APP}(:[A-Za-z0-9._-]+|@sha256:[0-9a-f]+)" "$BUILD_LOG" | tail -n 1 || true)"
[ -n "$IMAGE" ] || die "could not parse the pushed image reference from the build output above"

echo
echo "==> Built tenant image: $IMAGE"

if [ "$SKIP_CP" = "1" ]; then
  echo "==> SKIP_CP=1 set; not deploying the control plane."
  echo "    To finish manually:"
  echo "      fly secrets set TENANT_IMAGE=\"$IMAGE\" -a $CP_APP --stage"
  echo "      fly deploy -c $CP_TOML --dockerfile $CP_DOCKERFILE -a $CP_APP"
  echo "TENANT_IMAGE=$IMAGE"
  exit 0
fi

echo "==> Staging TENANT_IMAGE on the control plane ($CP_APP)"
# --stage records the secret without triggering its own restart; the deploy
# below rolls it out in one pass.
fly secrets set "TENANT_IMAGE=$IMAGE" -a "$CP_APP" --stage

echo "==> Deploying the control plane ($CP_APP)"
fly deploy -c "$CP_TOML" --dockerfile "$CP_DOCKERFILE" -a "$CP_APP"

echo
echo "==> Done."
echo "    New tenants launch on: $IMAGE"
echo "    Upgrade existing tenants in place with:"
echo "      pbctl upgrade <name>          # operator (all tenants)"
echo "      flybase upgrade <name>        # owner (their instance)"
echo "TENANT_IMAGE=$IMAGE"
