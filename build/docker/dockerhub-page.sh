#!/usr/bin/env bash
# Updates the repository's page on Docker Hub: its Overview, from
# dockerhub.md beside this script with the release's number and date filled
# in, and its one-line summary. The release job runs it once the images are
# published (docs/operations/releasing.md).
#
#   HUB_USER, HUB_TOKEN  a Docker Hub user, and a token of theirs with Read,
#                        Write and Delete access
#   HUB_IMAGE            the repository, such as tritonnetlabs/tritondrive
#   VERSION, MINOR       the release, such as 0.1.9, and its minor, 0.1
#   HUB_API              Docker Hub's API; tests point it elsewhere
set -euo pipefail

: "${HUB_USER:?}" "${HUB_TOKEN:?}" "${HUB_IMAGE:?}" "${VERSION:?}" "${MINOR:?}"
api=${HUB_API:-https://hub.docker.com/v2}

# The one-line summary, at most 100 bytes.
summary='Encrypted, redundant NAS made of your cloud accounts, served over SMB, NFS, SFTP, S3 and the web.'

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

date=$(date -u '+%-d %B %Y')
sed -e "s/{{VERSION}}/$VERSION/g" -e "s/{{MINOR}}/$MINOR/g" -e "s/{{DATE}}/$date/g" \
  "$(dirname "$0")/dockerhub.md" > "$tmp/page.md"
if left=$(grep -o '{{[^}]*}}' "$tmp/page.md"); then
  echo "dockerhub.md has something this script doesn't fill in: $(echo "$left" | sort -u | tr '\n' ' ')" >&2
  exit 1
fi
if [ "$(printf %s "$summary" | wc -c)" -gt 100 ]; then
  echo "The one-line summary is over Docker Hub's 100 bytes." >&2
  exit 1
fi
if [ "$(wc -c < "$tmp/page.md")" -gt 25000 ]; then
  echo "The page is over Docker Hub's 25,000 bytes." >&2
  exit 1
fi

# Sign in, for a token that lasts a few minutes. The secrets go through the
# environment, never on a command line.
code=$(jq -n '{identifier: env.HUB_USER, secret: env.HUB_TOKEN}' |
  curl -sS -o "$tmp/signin" -w '%{http_code}' -H 'Content-Type: application/json' --data @- "$api/auth/token")
if [ "$code" != 200 ]; then
  echo "Docker Hub refused the sign-in as $HUB_USER (HTTP $code): $(head -c 300 "$tmp/signin")" >&2
  exit 1
fi
jwt=$(jq -r .access_token "$tmp/signin")
if [ -z "$jwt" ] || [ "$jwt" = null ]; then
  echo "Docker Hub's sign-in gave no token." >&2
  exit 1
fi
if [ "${GITHUB_ACTIONS:-}" = true ]; then
  echo "::add-mask::$jwt"
fi
(umask 077 && printf 'Authorization: Bearer %s\n' "$jwt" > "$tmp/auth")

code=$(jq -n --rawfile page "$tmp/page.md" --arg summary "$summary" '{full_description: $page, description: $summary}' |
  curl -sS -o "$tmp/reply" -w '%{http_code}' -X PATCH -H @"$tmp/auth" -H 'Content-Type: application/json' \
    --data @- "$api/repositories/$HUB_IMAGE")
case $code in
  2[0-9][0-9]) echo "The page of $HUB_IMAGE on Docker Hub now shows $VERSION." ;;
  401 | 403)
    echo "Docker Hub didn't let $HUB_USER change the page of $HUB_IMAGE (HTTP $code): $(head -c 300 "$tmp/reply")" >&2
    echo "It needs a token with Read, Write and Delete access, from an administrator of the repository." >&2
    exit 1
    ;;
  *)
    echo "Docker Hub didn't take the page of $HUB_IMAGE (HTTP $code): $(head -c 300 "$tmp/reply")" >&2
    exit 1
    ;;
esac
