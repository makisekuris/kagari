#!/usr/bin/env bash
# Prepare a deployment-owned image before starting Kagari. stdout is the
# immutable reference to use for sandbox.image. Only the builder uses Docker.
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 || "$1" != /* ]]; then
  echo "usage: $0 ABSOLUTE_BOXLITE_HOME [TRUSTED_DOCKER_BUILD_CONTEXT]" >&2
  exit 2
fi
box_home=$1
repo=$(cd "$(dirname "$0")/.." && pwd)
context=${2:-"$repo/sandbox/images/spreadsheet"}
binary=${KAGARI_SANDBOX_BINARY:-boxlite}
mkdir -p -m 700 "$box_home"
tmp=$(mktemp -d)
registry_id=
cleanup() {
  if [[ -n "$registry_id" ]]; then docker stop "$registry_id" >&2; fi
  rm -f "$tmp/registry.json"
  rmdir "$tmp"
}
trap cleanup EXIT

# A random local port permits concurrent preparations for different homes.
registry_id=$(docker run --rm -d -p 127.0.0.1::5000 registry:2.8.3)
registry=$(docker port "$registry_id" 5000/tcp)
tag="$registry/kagari/workload:build"
docker build --provenance=false -t "$tag" "$context" >&2
docker push "$tag" >&2
digest=$(curl --noproxy '*' -fsSI -H 'Accept: application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json' \
  "http://$registry/v2/kagari/workload/manifests/build" | awk 'tolower($1) == "docker-content-digest:" {gsub(/\r/, "", $2); print $2}')
if [[ ! "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]; then
  echo "registry did not return the pushed image's sha256 digest" >&2
  exit 1
fi
python3 - "$box_home" "$registry" "$tmp/registry.json" <<'PY'
import json
import sys

home, host, output = sys.argv[1:]
with open(output, "w", encoding="utf-8") as f:
    json.dump({"home_dir": home, "image_registries": [{"host": host, "transport": "http"}]}, f)
PY
image="$registry/kagari/workload@$digest"
"$binary" --home "$box_home" --config "$tmp/registry.json" pull "$image" >&2
printf '%s\n' "$image"
