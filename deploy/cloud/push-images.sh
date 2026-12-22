#!/usr/bin/env bash
# Build and push the three images to a cloud registry, multi-arch, with SBOM
# and provenance attestations. Pin the printed digests in your overlays.
#
#   ./push-images.sh 111122223333.dkr.ecr.eu-west-1.amazonaws.com/synmon 0.3.0
#   ./push-images.sh europe-west4-docker.pkg.dev/synmon-prod/synmon 0.3.0
#   ./push-images.sh synmonprod.azurecr.io/synmon 0.3.0
# Log in first: aws ecr get-login-password | docker login --username AWS --password-stdin <registry>
#               gcloud auth configure-docker <region>-docker.pkg.dev
#               az acr login -n <acr>
set -euo pipefail
REG=${1:?registry prefix}; TAG=${2:?tag}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
PLATFORMS=${PLATFORMS:-linux/amd64,linux/arm64}
for spec in orchestrator:orchestrator ui:ui monitoring-center:monitoring-center; do
  name=${spec%%:*}; dir=${spec#*:}
  docker buildx build --platform "$PLATFORMS" --sbom=true --provenance=mode=max \
    -t "$REG/$name:$TAG" --push "$ROOT/$dir"
  echo "$REG/$name:$TAG@$(docker buildx imagetools inspect "$REG/$name:$TAG" --format '{{json .Manifest.Digest}}' | tr -d '"')"
done
