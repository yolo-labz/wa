#!/usr/bin/env bash
# verify-dokku-rollback-retention.sh --read-only [--expect-sha SHA] <app>...
# Validate the off-cache archive, not a tag or whatever is currently running.
set -euo pipefail
[[ ${1:-} == --read-only ]] || exit 2
shift
want=-
if [[ ${1:-} == --expect-sha ]]; then
  [[ ${2:-} =~ ^[0-9a-f]{40}$ ]] || exit 2
  want=$2; shift 2
fi
(( $# )) || exit 2
host=${DOKKU_HOST:-ProxMox.Dokku}; rc=0
for app in "$@"; do
  [[ $app == wa-burocracy || $app == wa-personal ]] || exit 2
  ssh -o BatchMode=yes -o ConnectTimeout=10 "$host" python3 - "$app" "$want" <<'REMOTE' || rc=1
import gzip, hashlib, json, re, sys, tarfile
from pathlib import Path

app, want = sys.argv[1:]
d = Path.home() / 'rollback-retention' / app

def require(ok, reason):
    if not ok:
        sys.exit(f'{app}: FAIL {reason}')

def digest(stream):
    h = hashlib.sha256()
    for block in iter(lambda: stream.read(1 << 20), b''):
        h.update(block)
    return h.hexdigest()

try:
    m = json.loads((d / 'latest.manifest.json').read_text())
    sha, img, name = m['git_sha'], m['image'], m['archive']
    require(m['app'] == app and re.fullmatch('[0-9a-f]{40}', sha), 'identity')
    require(want in ('-', sha), 'wrong revision')
    require(re.fullmatch('sha256:[0-9a-f]{64}', img), 'image ID')
    require(re.fullmatch(sha[:12] + r'-[0-9]{8}T[0-9]{6}Z\.tar\.gz', name), 'archive name')
    path = d / name
    require(not path.is_symlink() and path.is_file() and path.stat().st_size == m['bytes'], 'size')
    with path.open('rb') as archive:
        checksum = digest(archive)
    require(checksum == m['sha256'], 'sha256')
    # docker save by ID: one untagged image. Hash the actual config, not its filename.
    with gzip.open(path, 'rb') as stream, tarfile.open(fileobj=stream, mode='r:') as tar:
        entry, = json.load(tar.extractfile('manifest.json'))
        require(not entry.get('RepoTags'), 'unexpected image tags')
        config = tar.getmember(entry['Config'])
        require(config.isfile(), 'image config')
        require(img == 'sha256:' + digest(tar.extractfile(config)), 'image ID mismatch')
        while stream.read(1 << 20):  # include the gzip trailer
            pass
    print(f"{app}: PASS {sha} {img} {name} {checksum} {m['bytes']}")
except (OSError, EOFError, KeyError, TypeError, ValueError, AttributeError, tarfile.TarError):
    sys.exit(f'{app}: FAIL missing or invalid archive/manifest')
REMOTE
done
exit "$rc"
