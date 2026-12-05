"""Local privacy detector helper for Access Layer.

Runs the pinned ReDefiNER model with the pinned wallet rulebook on 127.0.0.1 and returns
proposed private spans. The app masks text and mints handles itself. Every request is
authenticated with a key that the helper reads once from an inherited file descriptor:
the app's session key for the bundled detector, or the pairing token for your own detector.

    python3 scripts/detector/server.py --model DIR --port PORT --key-fd 3 [--device auto] 3<KEY_FILE
"""
import argparse
import hashlib
import hmac
import json
import os
import re
import secrets
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

MODEL_ID = 'jungroo-ai/redefiner-0.8b'
MODEL_REVISION = '54c7b831c1020ba1a6712f31dec8ff5ded7ee607'
READY_LINE = 'accesslayer-detector ready'
REQUEST_FAILED = 'Detector request failed.'
THRESHOLD = 0.5
NONE_BIAS = 2.0
MAX_SPAN_TOKENS = 64
BATCH_SIZE = 4
MAX_BODY = 8 << 20  # a 256 KiB text stays under it after JSON escaping twice
NONCE_TTL = 30.0
LABELS = {'person': 'person', 'email': 'email', 'phone': 'phone', 'street_address': 'street_address',
          'account_id': 'account_id', 'order_id': 'order_id', 'wallet_alias': 'wallet_alias', 'contact_alias': 'contact_alias'}
HERE = Path(__file__).resolve().parent
POLICY = (HERE / 'policy.txt').read_text()
# The policy ID covers the rulebook and the label mapping, so an app and a helper that
# disagree on either refuse each other instead of failing on unknown labels.
POLICY_SHA256 = hashlib.sha256((POLICY + '\n' + json.dumps(LABELS, sort_keys=True)).encode()).hexdigest()
MANIFEST = HERE / 'model-manifest.json'
# Token files written before the key moved to a descriptor end without a newline.
KEY_LINE = re.compile(rb'[0-9a-f]{64}\n?')


def read_key(fd):
    """Reads the key from fd, closes fd, and exits with status 2 unless it is 64 lowercase hex characters.

    The writer sends the key followed by a newline, or closes its end after the key. The read stops at
    the first newline, so a writer may keep its end open, and nothing after that newline is read. A
    regular file without a trailing newline works through end of file. At most 65 bytes are read, so a
    65th byte that is not a newline is refused without waiting for more.
    """
    try:
        with os.fdopen(fd, 'rb') as f:
            data = f.readline(65)
    except OSError as e:
        print(f'Cannot read the key from file descriptor {fd}: {e.strerror}.', file=sys.stderr, flush=True)
        sys.exit(2)
    if not KEY_LINE.fullmatch(data):
        print(f'File descriptor {fd} must hold one line of 64 lowercase hex characters.', file=sys.stderr, flush=True)
        sys.exit(2)
    return bytes.fromhex(data[:64].decode())


def file_sha256(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for block in iter(lambda: f.read(1 << 20), b''):
            h.update(block)
    return h.hexdigest()


def verify_manifest(model_dir, manifest):
    """Raises ValueError unless model_dir holds exactly the listed files, each with its SHA-256.

    The message names one file relative to model_dir, never by its full path.
    """
    if manifest.get('model') != MODEL_ID or manifest.get('revision') != MODEL_REVISION:
        raise ValueError(f'the model manifest is not for {MODEL_ID}@{MODEL_REVISION}')
    model_dir = Path(model_dir)
    listed = manifest['files']
    found = set()
    for root, dirs, files in os.walk(model_dir):
        rel = Path(root).relative_to(model_dir)
        if rel == Path('.') and '.cache' in dirs:
            # hf download --local-dir keeps its metadata here, and the loader never reads it.
            dirs.remove('.cache')
        # os.walk does not descend into a linked folder, so it counts as one unlisted entry.
        found.update((rel / name).as_posix() for name in files + [d for d in dirs if os.path.islink(Path(root, d))])
    missing = sorted(set(listed) - found)
    if missing:
        raise ValueError(f'missing model file {missing[0]}')
    extra = sorted(found - set(listed))
    if extra:
        raise ValueError(f'unlisted file {extra[0]} in the model folder')
    for name in sorted(listed):
        try:
            digest = file_sha256(model_dir / name)
        except OSError:
            raise ValueError(f'cannot read model file {name}') from None
        if digest != listed[name]:
            raise ValueError(f'model file {name} does not match its SHA-256')


def check_model(model_dir, manifest):
    """Exits with status 3 and one stderr line that names the failing file when the model fails its manifest."""
    try:
        verify_manifest(model_dir, manifest)
    except ValueError as e:
        # The helper host shows this line as the reason, so it carries no path.
        print(f'Detector model refused: {e}.', file=sys.stderr, flush=True)
        sys.exit(3)


class State:
    def __init__(self, key):
        self.key = key
        self.model = None
        self.nonces = {}
        self.lock = threading.Lock()
        self.infer = threading.Lock()

    def mac(self, *parts):
        return hmac.new(self.key, b''.join(p.encode() + b'\n' for p in parts), hashlib.sha256).hexdigest()

    def new_nonce(self):
        now = time.monotonic()
        nonce = secrets.token_hex(16)
        with self.lock:
            self.nonces = {n: t for n, t in self.nonces.items() if t > now}
            self.nonces[nonce] = now + NONCE_TTL
        return nonce

    def take_nonce(self, nonce):
        with self.lock:
            expiry = self.nonces.pop(nonce, None)
        return expiry is not None and expiry > time.monotonic()


def load_model(state, model_dir, device):
    """Loads and warms up the model, then prints the ready line. Returns None, or the stage that failed."""
    stage = 'torch'
    try:
        import torch
        if device == 'auto':
            device = 'mps' if torch.backends.mps.is_available() else 'cpu'
        stage = 'redefiner'
        from redefiner import Tagger
        stage = 'tagger'  # Tagger.from_pretrained also loads the tokenizer
        model = Tagger.from_pretrained(Path(model_dir), device=device, max_span_tokens=MAX_SPAN_TOKENS)
        stage = 'warm-up'
        model.extract('warm up', rulebook=POLICY, threshold=THRESHOLD, none_bias=NONE_BIAS)
    except Exception:
        return stage
    state.model = model
    print(f'Detector model loaded on {device}.', file=sys.stderr, flush=True)
    # The helper host waits for this exact line on stdout, so nothing else goes to stdout.
    print(READY_LINE, flush=True)
    return None


def load_or_exit(state, model_dir, device):
    stage = load_model(state, model_dir, device)
    if stage:
        # The helper host shows this line as the reason, so it names the stage and carries no
        # path or exception text.
        print(f'Detector model failed to load: {stage}.', file=sys.stderr, flush=True)
        # This runs in the loading thread, where sys.exit would end only the thread.
        os._exit(3)


class Server(ThreadingHTTPServer):
    def handle_error(self, request, client_address):
        # The default prints the client address and a traceback, which can quote the request's text.
        print(REQUEST_FAILED, file=sys.stderr, flush=True)


def handler(state):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = 'HTTP/1.1'

        def log_message(self, *args):
            pass  # never log request content; log_request and log_error both end here

        def reply(self, status, obj):
            self.replied = True
            body = json.dumps(obj, ensure_ascii=False, separators=(',', ':')).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Cache-Control', 'no-store')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_POST(self):
            self.replied = False
            try:
                self.route()
            except Exception:
                # A fixed line: the exception text can quote the request's text.
                print(REQUEST_FAILED, file=sys.stderr, flush=True)
                self.close_connection = True
                if not self.replied:
                    try:
                        self.reply(500, {'error': 'internal error'})
                    except OSError:
                        pass

        def route(self):
            host = f'127.0.0.1:{self.server.server_address[1]}'
            length = int(self.headers.get('Content-Length') or 0)
            if self.headers.get('Host') != host or not 0 < length <= MAX_BODY \
                    or not (self.headers.get('Content-Type') or '').startswith('application/json'):
                return self.reply(400, {'error': 'bad request'})
            try:
                req = json.loads(self.rfile.read(length))
            except ValueError:
                return self.reply(400, {'error': 'bad request'})
            if self.path == '/v1/challenge':
                return self.challenge(req)
            if self.path == '/v1/detect':
                return self.detect(req)
            return self.reply(404, {'error': 'not found'})

        def challenge(self, req):
            client = req.get('client_nonce') if isinstance(req, dict) else None
            if not isinstance(client, str) or len(client) != 32:
                return self.reply(400, {'error': 'bad request'})
            ready = state.model is not None
            server = state.new_nonce()
            model = f'{MODEL_ID}@{MODEL_REVISION}'
            proof = state.mac('verity-detector/v1/helper', client, server, model, POLICY_SHA256, 'true' if ready else 'false')
            self.reply(200, {'server_nonce': server, 'ready': ready, 'model': model, 'policy': POLICY_SHA256, 'proof': proof})

        def detect(self, req):
            if not isinstance(req, dict) or not all(isinstance(req.get(k), str) for k in ('server_nonce', 'payload', 'mac')):
                return self.reply(400, {'error': 'bad request'})
            nonce, payload = req['server_nonce'], req['payload']
            want = state.mac('verity-detector/v1/request', nonce, hashlib.sha256(payload.encode()).hexdigest())
            if not state.take_nonce(nonce) or not hmac.compare_digest(want, req['mac']):
                return self.reply(403, {'error': 'unauthenticated'})
            try:
                texts = json.loads(payload)
            except ValueError:
                return self.reply(400, {'error': 'bad request'})
            if not isinstance(texts, list) or not all(isinstance(t, str) for t in texts) or state.model is None:
                return self.reply(400, {'error': 'bad request'})
            with state.infer:
                found = state.model.extract(texts, rulebook=POLICY, threshold=THRESHOLD, none_bias=NONE_BIAS,
                                            batch_size=BATCH_SIZE) if texts else []
            results = [[{'start': s['start'], 'end': s['end'], 'label': LABELS[s['label'].lower()],
                         'confidence': float(s['confidence'])} for s in spans if s['label'].lower() in LABELS]
                       for spans in found]
            out = json.dumps({'results': results}, separators=(',', ':'))
            self.reply(200, {'payload': out,
                             'mac': state.mac('verity-detector/v1/result', nonce, hashlib.sha256(out.encode()).hexdigest())})

    return Handler


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument('--model', required=True, help='folder that holds exactly the files of model-manifest.json')
    ap.add_argument('--port', type=int, required=True, help='port to listen on at 127.0.0.1')
    ap.add_argument('--key-fd', type=int, required=True, help='inherited file descriptor that holds the key')
    ap.add_argument('--device', default='auto', choices=['auto', 'mps', 'cpu'], help='auto uses mps when available')
    args = ap.parse_args()
    state = State(read_key(args.key_fd))
    model_dir = Path(args.model)
    # Check before binding, so a refused model leaves stderr with only the reason line.
    check_model(model_dir, json.loads(MANIFEST.read_text()))
    os.environ.setdefault('HF_HUB_OFFLINE', '1')
    os.environ.setdefault('TRANSFORMERS_OFFLINE', '1')
    # Bind before loading, so the ready line also means the port is ours.
    server = Server(('127.0.0.1', args.port), handler(state))
    port = server.server_address[1]
    print(f'Detector helper listening on 127.0.0.1:{port} (policy {POLICY_SHA256[:12]})', file=sys.stderr, flush=True)
    threading.Thread(target=load_or_exit, args=(state, model_dir, args.device), daemon=True).start()
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == '__main__':
    main()
