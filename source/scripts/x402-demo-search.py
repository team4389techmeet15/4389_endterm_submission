#!/usr/bin/env python3
"""Loopback x402 demo search service for manual chat tests (DA-51).

It answers GET /search like SearXNG, but charges one x402 `exact` payment with the
`erc7710` method on Ethereum Sepolia USDC per search:

1. A request without PAYMENT-SIGNATURE gets HTTP 402 and a PAYMENT-REQUIRED header.
2. A request with PAYMENT-SIGNATURE is checked for shape: x402 version 2, the exact
   offer it was given, the pinned DelegationManager, a permission context and a
   delegator. It then gets JSON results and a PAYMENT-RESPONSE header.

Limits: this server does not check signatures and does not redeem the payment on
chain, so no USDC moves. The Go tests in internal/x402 and internal/app check the
signatures (x402.VerifyPayment). It binds only to 127.0.0.1 and uses the standard
library only.

Usage:
  python3 scripts/x402-demo-search.py --port 8899 --price 100000
Then set Settings > Advanced > web search address to http://127.0.0.1:8899
"""

import argparse
import base64
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

SEPOLIA = "eip155:11155111"
SEPOLIA_USDC = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"
# MetaMask Delegation Framework v1.3.0 DelegationManager (internal/chain/registry).
DELEGATION_MANAGER = "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3"
# Synthetic demo addresses: a payee and a facilitator that hold nothing.
DEMO_PAY_TO = "0xd3e0000000000000000000000000000000000001"
DEMO_FACILITATOR = "0xd3e0000000000000000000000000000000000002"


def b64(obj):
    return base64.b64encode(json.dumps(obj, separators=(",", ":")).encode()).decode()


def unb64(value):
    return json.loads(base64.b64decode(value + "=" * (-len(value) % 4)))


class Handler(BaseHTTPRequestHandler):
    price = "100000"
    paid = 0

    def offer(self):
        return {
            "scheme": "exact",
            "network": SEPOLIA,
            "amount": self.price,
            "asset": SEPOLIA_USDC,
            "payTo": DEMO_PAY_TO,
            "maxTimeoutSeconds": 300,
            "extra": {"assetTransferMethod": "erc7710", "facilitatorAddresses": [DEMO_FACILITATOR]},
        }

    def do_GET(self):
        url = urlparse(self.path)
        if url.path.rstrip("/") != "/search":
            self.send_error(404)
            return
        query = parse_qs(url.query).get("q", [""])[0]
        sig = self.headers.get("PAYMENT-SIGNATURE")
        if not sig:
            self.send_response(402)
            self.send_header("PAYMENT-REQUIRED", b64({
                "x402Version": 2,
                "resource": {"url": "http://127.0.0.1:%d/search" % self.server.server_port},
                "accepts": [self.offer()],
            }))
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b"{}")
            print("402 sent: payment required")
            return
        reason = self.check(sig)
        if reason:
            self.send_response(402)
            self.send_header("PAYMENT-RESPONSE", b64({"success": False, "errorReason": reason, "transaction": "", "network": SEPOLIA}))
            self.end_headers()
            print("payment rejected:", reason)
            return
        Handler.paid += 1
        body = json.dumps({"results": [{
            "title": "x402 demo result %d" % Handler.paid,
            "url": "https://example.com/x402-demo",
            "content": "Paid demo content for the query of %d characters." % len(query),
        }]}).encode()
        self.send_response(200)
        self.send_header("PAYMENT-RESPONSE", b64({"success": True, "transaction": "", "network": SEPOLIA}))
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)
        print("200 sent: paid search number", Handler.paid)

    def check(self, sig):
        try:
            p = unb64(sig)
        except Exception:
            return "malformed_header"
        if p.get("x402Version") != 2:
            return "wrong_version"
        if p.get("accepted") != self.offer():
            return "offer_changed"
        payload = p.get("payload") or {}
        if str(payload.get("delegationManager", "")).lower() != DELEGATION_MANAGER.lower():
            return "wrong_delegation_manager"
        if not str(payload.get("permissionContext", "")).startswith("0x") or not payload.get("delegator"):
            return "missing_permission"
        return ""

    def log_message(self, *args):
        pass


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--port", type=int, default=8899)
    ap.add_argument("--price", default="100000", help="USDC base units per search (100000 = 0.10 USDC)")
    args = ap.parse_args()
    if not args.price.isdigit() or int(args.price) <= 0:
        ap.error("--price must be a positive integer")
    Handler.price = args.price
    print("x402 demo search on http://127.0.0.1:%d (price %s USDC base units)" % (args.port, args.price))
    ThreadingHTTPServer(("127.0.0.1", args.port), Handler).serve_forever()


if __name__ == "__main__":
    main()
