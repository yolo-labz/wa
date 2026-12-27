#!/usr/bin/env bash
# On the Dokku host: capture-dokku-rollback.sh [--expect-sha SHA] <app>...
# Save the exact running image by ID, without mutable tags or container Env.
set -euo pipefail
umask 077
root=${RETENTION_DIR:-$HOME/rollback-retention}
want=
if [[ ${1:-} == --expect-sha ]]; then
  [[ ${2:-} =~ ^[0-9a-f]{40}$ ]] || exit 2
  want=$2; shift 2
fi
(( $# )) || exit 2
for app in "$@"; do
  [[ $app == wa-burocracy || $app == wa-personal ]] || exit 2
  cid=$(sudo -n docker ps -q --filter "label=com.dokku.app-name=$app")
  [[ $cid =~ ^[0-9a-f]{12,64}$ ]] || { echo "capture: expected one running $app" >&2; exit 1; }
  img=$(sudo -n docker inspect -f '{{.Image}}' "$cid")
  sha=$(sudo -n docker exec "$cid" /usr/local/bin/wa version --json | sed -n 's/.*"commit":"\([0-9a-f]*\)".*/\1/p')
  [[ $img =~ ^sha256:[0-9a-f]{64}$ && $sha =~ ^[0-9a-f]{40}$ && ${want:-$sha} == "$sha" ]] || {
    echo "capture: unexpected $app image or revision" >&2; exit 1;
  }
  d="$root/$app"; mkdir -p "$d"
  out="$d/${sha:0:12}-$(date -u +%Y%m%dT%H%M%SZ).tar.gz"
  [[ ! -e $out ]] || { echo "capture: archive already exists" >&2; exit 1; }
  sudo -n docker save "$img" | gzip -6 > "$out.part"
  mv "$out.part" "$out"
  h=$(sha256sum "$out" | cut -d' ' -f1); sz=$(stat -c %s "$out")
  printf '{"app":"%s","image":"%s","git_sha":"%s","archive":"%s","sha256":"%s","bytes":%s,"captured_at":"%s"}\n' \
    "$app" "$img" "$sha" "${out##*/}" "$h" "$sz" "$(date -u +%FT%TZ)" > "$out.manifest.json"
  ln -sfn "${out##*/}.manifest.json" "$d/latest.manifest.json"
  # Keep the newest three captures per app.
  find "$d" -maxdepth 1 -regextype posix-extended -type f \
    -regex '.*/[0-9a-f]{12}-[0-9]{8}T[0-9]{6}Z\.tar\.gz' -printf '%T@ %p\0' |
    sort -zrn | tail -z -n +4 | while IFS= read -r -d '' row; do
      old=${row#* }
      rm -f -- "$old" "$old.manifest.json"
    done
  echo "capture: $app $sha $img ${out##*/} $h $sz"
done
