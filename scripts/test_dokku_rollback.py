"""Offline: python3 scripts/test_dokku_rollback.py. No Docker daemon or network."""
import hashlib
import io
import json
import shutil
import subprocess
import tarfile
import tempfile
import unittest
from pathlib import Path

SCRIPTS = Path(__file__).resolve().parent
APPS = ('wa-burocracy', 'wa-personal')
OLD = 'a' * 40
NEW = 'b' * 40


class FakeHost(unittest.TestCase):
    def install(self, name, body):
        target = self.bin / name
        target.write_text('#!/usr/bin/env bash\nset -eu\n' + body + '\n')
        target.chmod(0o700)

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.home = Path(temp.name)
        self.bin = self.home / 'bin'
        self.bin.mkdir()
        # No PATH fallback to ssh, sudo, Docker or any release command.
        for name in ('bash', 'python3', 'gzip', 'sha256sum', 'stat', 'find', 'sort',
                     'tail', 'sed', 'cut', 'cat', 'mkdir', 'mv', 'ln', 'rm', 'date',
                     'grep', 'awk', 'dirname', 'head', 'jq', 'timeout', 'seq', 'tee'):
            (self.bin / name).symlink_to(shutil.which(name))
        self.env = {'PATH': str(self.bin), 'HOME': str(self.home), 'OLD': OLD, 'NEW': NEW,
                    'PYTHONDONTWRITEBYTECODE': '1', 'LC_ALL': 'C'}
        self.install('ssh', '''while [[ $1 == -o ]]; do shift 2; done
[[ $1 == ProxMox.Dokku && $2 == python3 ]] || exit 98
shift; exec "$@"''')
        self.install('sudo', '[[ $1 == -n ]]; shift; exec "$@"')
        self.install('docker', r'''
case $1 in
  ps)
    case "${!#}" in
      *=wa-burocracy) echo 111111111111;;
      *=wa-personal) echo 222222222222;;
      *) exit 90;;
    esac
    if [[ -e $HOME/two ]]; then echo 333333333333; fi;;
  inspect)
    if [[ $3 == '{{.Image}}' ]]; then cat "$HOME/$4.image"
    else echo 'restarts=0 started=2026-12-26T23:21:40.12345Z'; fi;;
  exec) printf '{"commit":"%s"}\n' "$(cat "$HOME/$2.sha")";;
  save)
    echo "save $2" >> "$HOME/actions"
    cat "$HOME/$2.tar"
    [[ ! -e $HOME/save-failed ]];;
  *) exit 91;;
esac''')
        for i, app in enumerate(APPS, 1):
            config = json.dumps({'fixture': app}).encode()
            ident = hashlib.sha256(config).hexdigest()
            image = 'sha256:' + ident
            (self.home / (str(i) * 12 + '.image')).write_text(image)
            (self.home / (str(i) * 12 + '.sha')).write_text(OLD)
            path = 'blobs/sha256/' + ident if i == 1 else ident + '.json'
            meta = json.dumps([{'Config': path, 'RepoTags': None, 'Layers': []}]).encode()
            with tarfile.open(self.home / (image + '.tar'), 'w') as tar:
                for name, data in ((path, config), ('manifest.json', meta)):
                    member = tarfile.TarInfo(name)
                    member.size = len(data)
                    tar.addfile(member, io.BytesIO(data))
        self.manifest = self.home / 'rollback-retention' / APPS[0] / 'latest.manifest.json'

    def run_cmd(self, *args, code=0):
        p = subprocess.run(args, check=False, cwd=self.home, env=self.env,
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=120)
        self.assertEqual(p.returncode, code, f'{args}: {p.stdout}')
        return p.stdout

    def capture(self, code=0):
        return self.run_cmd('bash', SCRIPTS / 'capture-dokku-rollback.sh',
                            '--expect-sha', OLD, *APPS, code=code)

    def verify(self, sha=OLD, code=0):
        return self.run_cmd('bash', SCRIPTS / 'verify-dokku-rollback-retention.sh',
                            '--read-only', '--expect-sha', sha, *APPS, code=code)


class TestRetention(FakeHost):
    def test_verify_both_after_cache_retirement(self):
        self.capture()
        for path in self.home.glob('*.image'):
            path.unlink()
        self.assertEqual(self.verify().count(': PASS '), 2)
        self.assertIn('wrong revision', self.verify(NEW, 1))

    def test_wrong_image_config(self):
        self.capture()
        m = json.loads(self.manifest.read_text())
        m['image'] = 'sha256:' + 'c' * 64
        self.manifest.write_text(json.dumps(m))
        self.assertIn('image ID mismatch', self.verify(code=1))

    def test_corrupt_bytes(self):
        self.capture()
        path = self.manifest.parent / json.loads(self.manifest.read_text())['archive']
        path.write_bytes(b'!' * path.stat().st_size)
        self.assertIn('sha256', self.verify(code=1))

    def test_wrong_app(self):
        self.capture()
        m = json.loads(self.manifest.read_text())
        m['app'] = APPS[1]
        self.manifest.write_text(json.dumps(m))
        self.assertIn('identity', self.verify(code=1))

    def test_multiple_containers(self):
        (self.home / 'two').touch()
        self.capture(code=1)
        self.assertFalse(self.manifest.exists())

    def test_failed_save_does_not_publish(self):
        (self.home / 'save-failed').touch()
        self.capture(code=1)
        self.assertFalse(self.manifest.exists())

    def test_stale_binary(self):
        (self.home / '111111111111.sha').write_text(NEW)
        self.capture(code=1)
        self.assertFalse(self.manifest.exists())


if __name__ == '__main__':
    unittest.main()
