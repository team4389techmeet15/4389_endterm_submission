#!/usr/bin/env bash
# Downloads the latin subset of ocria-nano 1.0.0 (the pins of LiteParse 2.21.2,
# crates/liteparse/src/ocr/ocria/package.rs), checks each file, and packs them into
# models/ocria-nano-latin.bin, the bundle that models.go embeds.
# Bundle format: repeated (u32 LE name length, name, u32 LE data length, data).
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
base="https://huggingface.co/llamaindex/OCRia-nano-1/resolve/v1.0.0"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

pins=(
  "det.onnx 347580 70ea641d74c4d7d3acb734002cc1507350d8350ad44aeedc6f8ac6017dbcff7a"
  "det.meta.json 17 ada6b3c5de0800eb43fa81dbec714d47cd2a712a22952ef23cf38c805b27350e"
  "router.onnx 159029 daccb2e3ce3891b7cb95037ada3861e05fd288d7678d2a1e662d9483e04dd361"
  "rec_latin.onnx 943530 7ac8f6815b4b127f244c14f86c51f65224c82e022c1ee71f867f2be955be4da4"
  "rec_latin.charset.json 4933 d386eea5691a4f3d9e40f48a3979cf859caf626c3ec43214c7911a713e1f4ed0"
)
for pin in "${pins[@]}"; do
  read -r name size sum <<<"$pin"
  curl -fsSL --retry 3 -o "$work/$name" "$base/$name"
  got_size=$(wc -c <"$work/$name" | tr -d ' ')
  got_sum=$(shasum -a 256 "$work/$name" | cut -d' ' -f1)
  if [ "$got_size" != "$size" ] || [ "$got_sum" != "$sum" ]; then
    echo "fetch-models: $name does not match its pin" >&2
    exit 1
  fi
done

python3 - "$work" "$root/models/ocria-nano-latin.bin" <<'EOF'
import struct, sys
work, out = sys.argv[1], sys.argv[2]
names = ["det.onnx", "det.meta.json", "router.onnx", "rec_latin.onnx", "rec_latin.charset.json"]
with open(out, "wb") as f:
    for n in names:
        data = open(f"{work}/{n}", "rb").read()
        f.write(struct.pack("<I", len(n.encode())) + n.encode())
        f.write(struct.pack("<I", len(data)) + data)
EOF
shasum -a 256 "$root/models/ocria-nano-latin.bin" | cut -d' ' -f1 >"$root/models/ocria-nano-latin.bin.sha256"
echo "wrote models/ocria-nano-latin.bin ($(wc -c <"$root/models/ocria-nano-latin.bin" | tr -d ' ') bytes)"
