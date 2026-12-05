"""Tests for the detector helper that need neither torch nor the model.

    python3 -I -B -m unittest discover -s scripts/detector -p test_server.py
"""
import contextlib
import hashlib
import hmac
import http.client
import io
import json
import os
import re
import socket
import subprocess
import sys
import tempfile
import threading
import types
import unittest
from pathlib import Path
from unittest import mock

import server

KEY_HEX = '0123456789abcdef' * 4
SERVER_PY = Path(server.__file__).resolve()


def pipe_with(data):
    r, w = os.pipe()
    os.write(w, data)
    os.close(w)
    return r


def fd_is_open(fd):
    try:
        os.fstat(fd)
    except OSError:
        return False
    return True


class ReadKeyTest(unittest.TestCase):
    def test_read_key_from_fd(self):
        r = pipe_with(KEY_HEX.encode() + b'\n')
        self.assertEqual(server.read_key(r), bytes.fromhex(KEY_HEX))
        self.assertFalse(fd_is_open(r), 'read_key must close the key descriptor')

    def test_read_key_without_newline(self):
        # Token files written before the change hold the key with no trailing newline.
        r = pipe_with(KEY_HEX.encode())
        self.assertEqual(server.read_key(r), bytes.fromhex(KEY_HEX))

    def read_key_with_writer_open(self, data):
        """Calls read_key on a pipe whose writer stays open. Returns ('key', bytes) or ('exit', code)."""
        r, w = os.pipe()
        self.addCleanup(os.close, w)
        os.write(w, data)
        result = []

        def run():
            try:
                result.append(('key', server.read_key(r)))
            except SystemExit as e:
                result.append(('exit', e.code))

        t = threading.Thread(target=run, daemon=True)
        with contextlib.redirect_stderr(io.StringIO()):
            t.start()
            t.join(2)
        self.assertFalse(t.is_alive(), 'read_key waited for the writer to close')
        return result[0]

    def test_read_key_returns_at_newline_while_writer_is_open(self):
        self.assertEqual(self.read_key_with_writer_open(KEY_HEX.encode() + b'\n'), ('key', bytes.fromhex(KEY_HEX)))

    def test_long_line_refused_while_writer_is_open(self):
        for size in (65, 66):
            with self.subTest(size=size):
                self.assertEqual(self.read_key_with_writer_open(b'0' * size), ('exit', 2))

    def test_read_key_stops_at_first_newline(self):
        # The contract is one line: what follows it is never read, so a writer can keep its end open.
        r = pipe_with(KEY_HEX.encode() + b'\nnot read')
        self.assertEqual(server.read_key(r), bytes.fromhex(KEY_HEX))

    def test_short_key_exits(self):
        bad = {
            'short': KEY_HEX[:-1] + '\n',
            'long': KEY_HEX + 'a\n',
            '66 bytes before a newline': '0' * 66 + '\n',
            '65 bytes then end of file': KEY_HEX + 'a',
            'not hex': 'g' + KEY_HEX[1:] + '\n',
            'upper case': KEY_HEX.upper() + '\n',
            'blank line first': '\n' + KEY_HEX + '\n',
            'empty': '',
        }
        for name, data in bad.items():
            with self.subTest(name):
                r = pipe_with(data.encode())
                stderr = io.StringIO()
                with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(stderr):
                    server.read_key(r)
                self.assertEqual(cm.exception.code, 2)
                self.assertNotIn(KEY_HEX[:16], stderr.getvalue(), 'the error must not echo key material')

    def test_closed_fd_exits(self):
        r = pipe_with(KEY_HEX.encode())
        os.close(r)
        with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(io.StringIO()):
            server.read_key(r)
        self.assertEqual(cm.exception.code, 2)


class CommandLineTest(unittest.TestCase):
    def run_server(self, *args):
        # Every case fails in argument parsing, so the helper never reads a key or binds a port.
        # Port 1 needs root and HOME is empty, so a helper that got further still touches nothing.
        with tempfile.TemporaryDirectory() as home:
            return subprocess.run([sys.executable, '-I', str(SERVER_PY), *args], env={'HOME': home},
                                  capture_output=True, text=True, timeout=60, stdin=subprocess.DEVNULL)

    def test_no_token_options(self):
        base = ['--model', 'model', '--port', '1', '--key-fd', '3']
        for extra in (['--reset-token'], ['--token-file', 'pairing-token']):
            with self.subTest(extra[0]):
                p = self.run_server(*base, *extra)
                self.assertEqual(p.returncode, 2, p.stderr)
                self.assertIn('unrecognized arguments', p.stderr)
                self.assertIn(extra[0], p.stderr)
        for name in ('TOKEN_FILE', 'load_key'):
            self.assertFalse(hasattr(server, name), name)

    def test_port_and_key_fd_required(self):
        for missing, args in (('--port', ['--model', 'model', '--key-fd', '3']),
                              ('--key-fd', ['--model', 'model', '--port', '1'])):
            with self.subTest(missing):
                p = self.run_server(*args)
                self.assertEqual(p.returncode, 2, p.stderr)
                self.assertIn('required', p.stderr)
                self.assertIn(missing, p.stderr)

    def test_device_choices(self):
        p = self.run_server('--model', 'model', '--port', '1', '--key-fd', '3', '--device', 'cuda')
        self.assertEqual(p.returncode, 2, p.stderr)
        self.assertIn('invalid choice', p.stderr)
        for choice in ('auto', 'mps', 'cpu'):
            self.assertIn(choice, p.stderr)


def sha256(data):
    return hashlib.sha256(data).hexdigest()


class ManifestTest(unittest.TestCase):
    FILES = {
        'config.json': b'{"format": "int8"}',
        'model.safetensors': b'weights',
        'tokenizer.json': b'{"tokenizer": true}',
        'LICENSE': b'license text',
    }

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        for name, data in self.FILES.items():
            (self.dir / name).write_bytes(data)
        self.manifest = {'model': server.MODEL_ID, 'revision': server.MODEL_REVISION,
                         'files': {name: sha256(data) for name, data in self.FILES.items()}}

    def assertRefused(self, name):
        with self.assertRaises(ValueError) as cm:
            server.verify_manifest(self.dir, self.manifest)
        self.assertIn(name, str(cm.exception))
        self.assertNotIn(str(self.dir), str(cm.exception), 'the reason names the file, not its path')

    def assertRefusedWith(self, extra):
        path = self.dir / extra
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(b'not listed')
        try:
            self.assertRefused(extra)
        finally:
            path.unlink()

    def test_manifest_match_accepted(self):
        self.assertIsNone(server.verify_manifest(self.dir, self.manifest))

    def test_manifest_through_symlinks_accepted(self):
        # A Hugging Face cache snapshot links each file to a blob outside the folder.
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        snapshot = Path(tmp.name) / 'snapshot'
        snapshot.mkdir()
        for name in self.FILES:
            (snapshot / name).symlink_to(self.dir / name)
        self.assertIsNone(server.verify_manifest(snapshot, self.manifest))

    def test_manifest_mismatch_refused(self):
        for name in self.FILES:
            with self.subTest(name):
                path = self.dir / name
                path.write_bytes(self.FILES[name] + b' changed')
                try:
                    self.assertRefused(name)
                finally:
                    path.write_bytes(self.FILES[name])

    def test_manifest_missing_file_refused(self):
        (self.dir / 'tokenizer.json').unlink()
        self.assertRefused('tokenizer.json')

    def test_manifest_extra_file_refused(self):
        for extra in ('adapter_config.json', 'nested/modeling_extra.py', 'nested/.cache/x.metadata', '.cache'):
            with self.subTest(extra):
                self.assertRefusedWith(extra)

    def test_manifest_ignores_top_level_cache_folder(self):
        # hf download --local-dir writes its download metadata here.
        for name in ('.cache/huggingface/.gitignore', '.cache/huggingface/download/model.safetensors.metadata'):
            path = self.dir / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b'metadata')
        self.assertIsNone(server.verify_manifest(self.dir, self.manifest))
        for extra in ('README.md', 'benchmarks/scores.json', 'docs/assets/x.png'):
            with self.subTest(extra):
                self.assertRefusedWith(extra)

    def test_manifest_unreadable_file_refused(self):
        path = self.dir / 'tokenizer.json'
        path.chmod(0)
        self.addCleanup(path.chmod, 0o600)
        self.assertRefused('tokenizer.json')

    def test_manifest_symlinked_folder_refused(self):
        (self.dir / 'linked').symlink_to(self.dir, target_is_directory=True)
        self.assertRefused('linked')

    def test_manifest_other_revision_refused(self):
        for field, value in (('model', 'someone/other-model'), ('revision', '0' * 40)):
            with self.subTest(field):
                manifest = dict(self.manifest, **{field: value})
                with self.assertRaises(ValueError):
                    server.verify_manifest(self.dir, manifest)


class CheckModelTest(unittest.TestCase):
    def model_dir(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        for name, data in ManifestTest.FILES.items():
            Path(tmp.name, name).write_bytes(data)
        return Path(tmp.name)

    def check(self, model_dir):
        manifest = {'model': server.MODEL_ID, 'revision': server.MODEL_REVISION,
                    'files': {name: sha256(data) for name, data in ManifestTest.FILES.items()}}
        server.check_model(model_dir, manifest)

    def test_accepted_model_passes_quietly(self):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            self.check(self.model_dir())
        self.assertEqual(stderr.getvalue(), '')

    def test_refused_model_exits_with_one_line(self):
        def change(d):
            (d / 'tokenizer.json').write_bytes(b'changed')

        def remove(d):
            (d / 'LICENSE').unlink()

        def add(d):
            (d / 'nested').mkdir()
            (d / 'nested/extra.py').write_bytes(b'not listed')

        for break_model, reason in ((change, 'model file tokenizer.json does not match its SHA-256'),
                                    (remove, 'missing model file LICENSE'),
                                    (add, 'unlisted file nested/extra.py in the model folder')):
            with self.subTest(reason):
                d = self.model_dir()
                break_model(d)
                stderr = io.StringIO()
                with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(stderr):
                    self.check(d)
                self.assertEqual(cm.exception.code, 3)
                self.assertEqual(stderr.getvalue(), f'Detector model refused: {reason}.\n')

    def test_server_exits_before_listening(self):
        # The committed manifest against an empty folder. Port 1 needs root, so a helper that
        # bound before the check would fail with a different message.
        with tempfile.TemporaryDirectory() as home, tempfile.TemporaryDirectory() as model:
            r, w = os.pipe()
            os.write(w, KEY_HEX.encode() + b'\n')
            os.close(w)
            try:
                p = subprocess.run([sys.executable, '-I', str(SERVER_PY), '--model', model, '--port', '1',
                                    '--key-fd', str(r)], env={'HOME': home}, pass_fds=(r,), capture_output=True,
                                   text=True, timeout=60, stdin=subprocess.DEVNULL)
            finally:
                os.close(r)
        self.assertEqual(p.returncode, 3, p.stderr)
        self.assertEqual(p.stderr, 'Detector model refused: missing model file LICENSE.\n')
        self.assertEqual(p.stdout, '')


class CommittedManifestTest(unittest.TestCase):
    def test_committed_manifest_lists_the_release_files(self):
        manifest = json.loads((SERVER_PY.parent / 'model-manifest.json').read_text())
        self.assertEqual(manifest['model'], server.MODEL_ID)
        self.assertEqual(manifest['revision'], server.MODEL_REVISION)
        # redefiner 1.0.11 RELEASE_FILES: what Tagger.from_pretrained reads, plus the license notices.
        self.assertEqual(sorted(manifest['files']), sorted([
            'config.json', 'model.safetensors', 'tokenizer.json', 'tokenizer_config.json', 'vocab.json',
            'merges.txt', 'chat_template.jinja', 'LICENSE', 'NOTICE']))
        self.assertEqual(manifest['files']['model.safetensors'],
                         '8650567b860d59f01b1b930097a176cd4c99764e34e9d89446425d08954cf111')
        for name, digest in manifest['files'].items():
            self.assertRegex(digest, r'\A[0-9a-f]{64}\Z', name)


class FakeTagger:
    loaded_on = None

    @classmethod
    def from_pretrained(cls, path, device, max_span_tokens):
        cls.loaded_on = device
        return cls()

    def extract(self, *args, **kwargs):
        return []


def fake_modules(mps):
    torch = types.ModuleType('torch')
    torch.backends = types.SimpleNamespace(mps=types.SimpleNamespace(is_available=lambda: mps))
    redefiner = types.ModuleType('redefiner')
    redefiner.Tagger = FakeTagger
    return {'torch': torch, 'redefiner': redefiner}


STAGES = ('torch', 'redefiner', 'tagger', 'warm-up')
MARK = 'exception text that must not reach stderr'


def stage_modules(stage):
    """sys.modules entries that make load_model fail at stage, or every detect request fail for 'request'."""
    class FailingTagger(FakeTagger):
        @classmethod
        def from_pretrained(cls, path, device, max_span_tokens):
            if stage == 'tagger':
                raise OSError(f'{MARK} {path}')
            return cls()

        def extract(self, texts, **kwargs):
            if stage == 'warm-up':
                raise RuntimeError(MARK)
            if stage == 'request' and isinstance(texts, list):
                raise ValueError(f'cannot tag {texts!r}')  # quotes the request's text, as a real failure can
            return []

    modules = fake_modules(mps=False)
    modules['redefiner'].Tagger = FailingTagger
    if stage in ('torch', 'redefiner'):
        modules[stage] = None  # import of a None entry raises ImportError
    return modules


# Runs server.main() with the failing modules of one stage, a temporary manifest and port 0.
STAGE_DRIVER = '''
import sys
from pathlib import Path
detector, stage, manifest, model, fd = sys.argv[1:6]
sys.path.insert(0, detector)
import server
import test_server
sys.modules.update(test_server.stage_modules(stage))
server.MANIFEST = Path(manifest)
sys.argv = ['server.py', '--model', model, '--port', '0', '--key-fd', fd, '--device', 'cpu']
server.main()
'''


class LoadModelTest(unittest.TestCase):
    def setUp(self):
        FakeTagger.loaded_on = None

    def load(self, device, mps=False, tagger=FakeTagger):
        state = server.State(bytes.fromhex(KEY_HEX))
        stdout, stderr = io.StringIO(), io.StringIO()
        modules = fake_modules(mps)
        modules['redefiner'].Tagger = tagger
        with mock.patch.dict(sys.modules, modules), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            failed = server.load_model(state, Path('model'), device)
        self.assertIsNone(failed)
        return state, stdout.getvalue()

    def test_ready_line_exact(self):
        self.assertEqual(server.READY_LINE, 'accesslayer-detector ready')
        state, out = self.load('cpu')
        self.assertIsNotNone(state.model)
        self.assertEqual(out, 'accesslayer-detector ready\n', 'the ready line is the only stdout line')

    def test_auto_device(self):
        for mps, want in ((True, 'mps'), (False, 'cpu')):
            with self.subTest(mps=mps):
                self.load('auto', mps=mps)
                self.assertEqual(FakeTagger.loaded_on, want)
        self.load('cpu', mps=True)
        self.assertEqual(FakeTagger.loaded_on, 'cpu')

    def test_load_failure_names_stage(self):
        # --device cpu still imports torch first, so a missing torch is named as torch.
        for stage in STAGES:
            with self.subTest(stage):
                state = server.State(bytes.fromhex(KEY_HEX))
                stdout, stderr = io.StringIO(), io.StringIO()
                with mock.patch.dict(sys.modules, stage_modules(stage)), \
                        contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                    failed = server.load_model(state, Path('model'), 'cpu')
                self.assertEqual(failed, stage)
                self.assertIsNone(state.model)
                self.assertEqual(stdout.getvalue(), '', 'no ready line')
                self.assertEqual(stderr.getvalue(), '')


LISTENING = re.compile(rf'Detector helper listening on 127\.0\.0\.1:(\d+) \(policy {server.POLICY_SHA256[:12]}\)')


def driver_command(tmp, stage):
    """The STAGE_DRIVER command and the key descriptor it inherits. The caller closes the descriptor."""
    model = Path(tmp, 'model')
    model.mkdir()
    (model / 'model.safetensors').write_bytes(b'weights')
    manifest = Path(tmp, 'manifest.json')
    manifest.write_text(json.dumps({'model': server.MODEL_ID, 'revision': server.MODEL_REVISION,
                                    'files': {'model.safetensors': sha256(b'weights')}}))
    r = pipe_with(KEY_HEX.encode() + b'\n')
    return [sys.executable, '-I', '-B', '-c', STAGE_DRIVER, str(SERVER_PY.parent), stage, str(manifest), str(model),
            str(r)], r


class LoadFailureExitTest(unittest.TestCase):
    def test_load_failure_exits_with_one_line(self):
        for stage in STAGES:
            with self.subTest(stage), tempfile.TemporaryDirectory() as tmp:
                cmd, r = driver_command(tmp, stage)
                try:
                    # A helper that keeps listening after the failure hits the timeout.
                    p = subprocess.run(cmd, env={'HOME': tmp}, pass_fds=(r,), capture_output=True, text=True,
                                       timeout=20, stdin=subprocess.DEVNULL)
                finally:
                    os.close(r)
                self.assertEqual(p.returncode, 3, p.stderr)
                lines = p.stderr.splitlines()
                self.assertEqual(len(lines), 2, p.stderr)
                self.assertRegex(lines[0], LISTENING)
                self.assertEqual(lines[1], f'Detector model failed to load: {stage}.')
                self.assertEqual(p.stdout, '')


class RequestFailureTest(unittest.TestCase):
    MARKER = 'private-text-marker-7731'

    def test_handle_error_writes_one_fixed_line(self):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            try:
                raise ValueError(self.MARKER)
            except ValueError:
                server.Server.handle_error(None, None, ('127.0.0.1', 47321))
        self.assertEqual(stderr.getvalue(), 'Detector request failed.\n')

    def test_failed_request_keeps_its_text_out_of_stderr(self):
        with tempfile.TemporaryDirectory() as tmp:
            cmd, r = driver_command(tmp, 'request')
            p = subprocess.Popen(cmd, env={'HOME': tmp}, pass_fds=(r,), stdout=subprocess.PIPE,
                                 stderr=subprocess.PIPE, text=True, stdin=subprocess.DEVNULL)
            os.close(r)
            watchdog = threading.Timer(60, p.kill)
            watchdog.start()
            try:
                first = p.stderr.readline()
                port = int(LISTENING.fullmatch(first.rstrip('\n')).group(1))
                self.assertEqual(p.stdout.readline(), 'accesslayer-detector ready\n')
                replies = self.send_requests(port)
            finally:
                p.terminate()
                out, err = p.communicate(timeout=20)
                watchdog.cancel()
        err = first + err
        self.assertNotIn(self.MARKER, err + out, 'request text reached the log')
        self.assertNotIn('Traceback', err)
        self.assertEqual(err.splitlines()[1:], ['Detector model loaded on cpu.', 'Detector request failed.',
                                                'Detector request failed.'])
        self.assertEqual(replies['unknown path'], '404 {"error":"not found"}')
        self.assertEqual(replies['detect raises'], '500 {"error":"internal error"}')
        self.assertEqual(replies['bad length'], '500 {"error":"internal error"}')

    def send_requests(self, port):
        host = f'127.0.0.1:{port}'
        replies = {}

        def post(path, obj):
            c = http.client.HTTPConnection('127.0.0.1', port, timeout=10)
            try:
                c.request('POST', path, json.dumps(obj), {'Content-Type': 'application/json'})
                resp = c.getresponse()
                return resp.status, resp.read().decode()
            except (http.client.HTTPException, ConnectionError):
                return 0, ''  # the server closed the connection without a reply
            finally:
                c.close()

        def raw(data):
            with socket.create_connection(('127.0.0.1', port), timeout=10) as s:
                s.sendall(data)
                return s.makefile('rb').read().decode(errors='replace')

        # The access log: a marker in the path and in a request line the server cannot parse.
        status, body = post(f'/v1/{self.MARKER}', {'x': self.MARKER})
        replies['unknown path'] = f'{status} {body}'
        replies['bad method'] = raw(f'GARBAGE /{self.MARKER} HTTP/1.1\r\nHost: {host}\r\n\r\n'.encode())
        # A Content-Length that int() refuses quotes the header in its exception text.
        bad_length = raw(f'POST /v1/detect HTTP/1.1\r\nHost: {host}\r\nContent-Type: application/json\r\n'
                         f'Content-Length: {self.MARKER}\r\n\r\n'.encode())
        status_line = bad_length.split('\r\n', 1)[0]  # empty when the server closed without a reply
        replies['bad length'] = f'{status_line[9:12]} {bad_length.rsplit(chr(10), 1)[-1]}'
        # A detect request whose text the model fails on.
        key = bytes.fromhex(KEY_HEX)
        status, body = post('/v1/challenge', {'client_nonce': '0' * 32})
        nonce = json.loads(body)['server_nonce']
        payload = json.dumps([f'Send 5 USDC to {self.MARKER}'])
        parts = ('verity-detector/v1/request', nonce, hashlib.sha256(payload.encode()).hexdigest())
        mac = hmac.new(key, b''.join(part.encode() + b'\n' for part in parts), hashlib.sha256).hexdigest()
        status, body = post('/v1/detect', {'server_nonce': nonce, 'payload': payload, 'mac': mac})
        replies['detect raises'] = f'{status} {body}'
        return replies


if __name__ == '__main__':
    unittest.main()
