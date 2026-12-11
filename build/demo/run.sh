#!/bin/sh
# Records docs/assets/demo.gif from this checkout: builds the image with
# Samba, starts a throwaway node, fills it with made-up content, walks the
# web app in a browser and writes the GIF. Everything it starts is removed
# afterwards. Needs Docker with /dev/fuse (Docker Desktop has it).
#
#   sh build/demo/run.sh
#   VERSION=0.2.0 sh build/demo/run.sh   # the version the sidebar shows
set -eu
cd "$(dirname "$0")"
if [ -z "${VERSION:-}" ]; then
  VERSION=$(git describe --tags --abbrev=0 2>/dev/null | sed 's/^v//') || VERSION=dev
fi
export VERSION

trap 'docker compose --profile steps down -v --remove-orphans' EXIT
docker compose --profile steps down -v --remove-orphans
docker compose up -d --build --wait nas
docker compose run --rm setup
docker compose run --rm record
docker compose run --rm gif
