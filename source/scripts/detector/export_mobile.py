"""Exports the pinned privacy detector for the mobile app (Proposal DA-123, docs/design/mobile.md, section 8).

The phone runs the same model as the desktop helper (server.py): ReDefiNER 0.8B with the pinned policy. A phone
cannot run Python, so the model is split in two:

  backbone  the Qwen3.5 text model, written as a Hugging Face folder in bfloat16 for llama.cpp's
            convert_hf_to_gguf.py (scripts/build-ios-detector.sh turns it into a Q8_0 GGUF);
  head      everything else, in detector-head.safetensors (float32) and detector-meta.json: the span head, and the
            parts that depend only on the fixed policy, computed here once with the exact model.

The policy never changes at run time, so its prefix (the rulebook with one marker after each type) is computed
here: its input embeddings with the marker vector in place, and the label keys label_proj(marker states). The phone
feeds the prefix embeddings to the backbone once, keeps that state, and runs each query after it.

It also writes detector-fixture.json: texts with the tokens and spans the Python model gives, which the phone port
is tested against.

    detvenv/bin/python scripts/detector/export_mobile.py --model MODEL_DIR --out OUT_DIR
"""
import argparse
import hashlib
import json
import shutil
from pathlib import Path

import torch
from safetensors.torch import save_file

import server  # noqa: E402  the pinned policy, labels and inference settings of the desktop helper

FIXTURE_TEXTS = [
    "Send 0.5 ETH to my sister Maria Gonzalez, her email is maria.g@example.com.",
    "Call me at +1 415 555 0134 after 6pm, I live at 221B Baker Street, London.",
    "Pay invoice INV-20391 from my Coinbase account 4471-0092 please.",
    "What is the price of ETH today?",
    "Swap 100 USDC to WETH on Uniswap.",
    "Tell Dr. Rajesh Kumar that order #A77-1029 shipped to 12 Rue de Rivoli, Paris.",
    "",
    "Reach Anna at anna@proton.me or on +44 20 7946 0958. Ships to 9 Elm Road. " * 12,
    "hey can you send 20 usdc to jake, he paid for dinner last night",
    "My landlord Mr. Okafor wants the rent by friday, his number is 0803 555 2291",
    "Bridge 0.1 ETH from Sepolia to Base Sepolia please",
    "Refund for order 112-4459023-7781 never arrived, contact support@shopify.com",
    "I'm Priya Natarajan and I live at Flat 4, 18 Garden Lane, Bengaluru 560034.",
    "What's my balance?",
    "send 5 dai to mom",
    "Pay Lena Fischer 250 EUR for the design work, IBAN DE89 3704 0044 0532 0130 00",
    "Is Uniswap safer than Curve for stablecoin swaps?",
    "Please email the receipt to j.doe+crypto@gmail.com and cc my accountant Sam",
    "Revoke the allowance I gave to 1inch last week.",
    "Ticket #88213: my withdrawal to Kraken account KR-77812 is stuck",
    "Can you explain how gas fees work on Ethereum?",
    "Send the same amount as last time to my brother's wallet",
    "Dr. Emily Chen, 4500 Fifth Ave, Pittsburgh PA 15213, phone (412) 555-0199",
    "Tip 0.01 ETH to the author of that article, her handle is @ana_builds",
    "Stake 32 ETH with Lido and tell me the APR",
    "Ask Rahul if he received the 100 USDC I sent on Monday",
    "My PayPal is marco.rossi@outlook.it, send the refund there",
    "Order 7731 was delivered to the wrong address: 77 Sunset Blvd instead of 77 Sunrise Blvd",
    "Swap all my WETH to USDC but keep 0.05 ETH for gas",
    "Customer ID 0049-2281-55, account holder Sofia Alvarez",
    "Remind me to pay Aunt Margaret back next week",
    "Who created Ethereum?",
    "Call 911",
    "Text Ben at +1 (646) 555-0187 that the funds are on the way",
    "Wire $1,200 to Northwind Traders, account 000123456789, routing 021000021",
    "Lend 500 USDC on Aave and borrow ETH against it",
    "Deliver to: Kenji Watanabe, 3-5-1 Shibuya, Tokyo 150-0002",
    "My cousin Aisha's wallet is the one I saved as 'aisha main'",
    "Check if invoice INV-2026-0042 from Globex was paid",
    "Send 1 ETH to vitalik.eth",
    "The shipment tracking number is 1Z999AA10123456784",
    "Let my friend Tom know I can't make it, his email is tom.h@fastmail.com",
    "Close my GMX position on ETH",
]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--model", required=True, type=Path)
    ap.add_argument("--out", required=True, type=Path)
    args = ap.parse_args()
    out: Path = args.out
    out.mkdir(parents=True, exist_ok=True)

    from redefiner import Tagger
    from redefiner.rulebook import QUERY_HEAD, QUERY_MID

    tagger = Tagger.from_pretrained(args.model, device="cpu", max_span_tokens=server.MAX_SPAN_TOKENS)
    model, enc = tagger.model, tagger.encoder
    rb = enc.rulebook(server.POLICY)
    types = rb.types
    labels = {t: server.LABELS[t.lower()] for t in types if t.lower() in server.LABELS}

    with torch.no_grad():
        ids = torch.tensor([rb.ids])
        mm = torch.zeros_like(ids, dtype=torch.bool)
        mm[0, rb.marker_pos] = True
        prefix_embd = model.embed(ids, mm)[0].float().contiguous()
        markers, _, _ = model.encode_prefix(rb.ids, rb.marker_pos)
        keys = torch.cat([model.label_proj(markers.float()), model.none[None]], dim=0).float().contiguous()

    head = {
        "prefix_embd": prefix_embd,
        "label_keys": keys,
        "start.weight": model.start.weight, "start.bias": model.start.bias,
        "end.weight": model.end.weight, "end.bias": model.end.bias,
        "width.weight": model.width.weight,
        "span_mlp.0.weight": model.span_mlp[0].weight, "span_mlp.0.bias": model.span_mlp[0].bias,
        "span_mlp.2.weight": model.span_mlp[2].weight, "span_mlp.2.bias": model.span_mlp[2].bias,
        "exists.weight": model.exists.weight, "exists.bias": model.exists.bias,
    }
    save_file({k: v.detach().float().contiguous() for k, v in head.items()}, str(out / "detector-head.safetensors"))

    meta = {
        "model": f"{server.MODEL_ID}@{server.MODEL_REVISION}",
        "policy": server.POLICY_SHA256,
        "types": types,
        "labels": labels,
        "query_head": enc.encode(QUERY_HEAD),
        "query_mid": enc.encode(QUERY_MID),
        "prefix_len": len(rb.ids),
        "max_query_tokens": tagger.max_q,
        "max_span_tokens": server.MAX_SPAN_TOKENS,
        "width_rows": model.width.num_embeddings,
        "d_span": model.d_span,
        "threshold": server.THRESHOLD,
        "none_bias": server.NONE_BIAS,
        "head_sha256": hashlib.sha256((out / "detector-head.safetensors").read_bytes()).hexdigest(),
    }
    (out / "detector-meta.json").write_text(json.dumps(meta, indent=1) + "\n")

    fixture = []
    found = tagger.extract(FIXTURE_TEXTS, rulebook=server.POLICY, threshold=server.THRESHOLD,
                           none_bias=server.NONE_BIAS, batch_size=server.BATCH_SIZE)
    for text, spans in zip(FIXTURE_TEXTS, found):
        tids, offs = enc.tokens(text)
        fixture.append({"text": text, "ids": tids, "offsets": offs,
                        "spans": [{"start": s["start"], "end": s["end"], "label": s["label"],
                                   "confidence": s["confidence"]} for s in spans]})
    (out / "detector-fixture.json").write_text(json.dumps(fixture, indent=1, ensure_ascii=False) + "\n")

    write_backbone(args.model, model, out / "backbone")
    print(f"types {types}, prefix {len(rb.ids)} tokens, {sum(len(f['spans']) for f in fixture)} fixture spans")


def write_backbone(model_dir: Path, model, dst: Path):
    """The backbone as a Hugging Face Qwen3_5ForCausalLM folder in bfloat16, for convert_hf_to_gguf.py."""
    from redefiner.model import Int8Embedding, Int8Linear

    dst.mkdir(parents=True, exist_ok=True)
    lm = model.lm
    state = {}
    for name, mod in lm.named_modules():
        if isinstance(mod, Int8Linear):
            state[f"model.{name}.weight"] = (mod.q.float() * mod.scale[:, None]).to(torch.bfloat16)
            if mod.bias is not None:
                state[f"model.{name}.bias"] = mod.bias.detach().to(torch.bfloat16)
        elif isinstance(mod, Int8Embedding):
            state[f"model.{name}.weight"] = mod.weight.to(torch.bfloat16)
    for name, p in lm.named_parameters():
        key = f"model.{name}"
        if key not in state and not name.endswith((".q", ".scale")):
            state[key] = p.detach().to(torch.bfloat16)
    for name, b in lm.named_buffers():
        key = f"model.{name}"
        if name.startswith("rotary_emb") or key in state or name.endswith((".q", ".scale")):
            continue
        state[key] = b.detach().to(torch.bfloat16)
    save_file({k: v.contiguous() for k, v in state.items()}, str(dst / "model.safetensors"))
    cfg = json.loads((model_dir / "config.json").read_text())
    text = dict(cfg["text_config"])
    text["architectures"] = ["Qwen3_5ForCausalLM"]
    text["model_type"] = "qwen3_5_text"
    text["torch_dtype"] = "bfloat16"
    (dst / "config.json").write_text(json.dumps(text, indent=1) + "\n")
    for f in ("tokenizer.json", "tokenizer_config.json", "vocab.json", "merges.txt", "chat_template.jinja"):
        shutil.copy(model_dir / f, dst / f)


if __name__ == "__main__":
    main()
