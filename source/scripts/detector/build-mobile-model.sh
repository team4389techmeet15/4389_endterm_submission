#!/usr/bin/env bash
# Builds the privacy detector model of the iOS app (Proposal DA-123, docs/design/mobile.md, section 8).
# The GitHub workflow .github/workflows/mobile-detector.yml runs it on a GitHub machine; it is not
# meant to run on a developer's computer, because it loads the full model and compiles llama.cpp.
#
#   scripts/detector/build-mobile-model.sh <out dir> <work dir>
#
# Inputs, all pinned:
#   - the desktop helper's model, jungroo-ai/redefiner-0.8b at the revision in model-manifest.json,
#     each file checked against its SHA-256;
#   - the detector's Python packages, hash-locked in requirements-linux-cpu.txt (PYTHON is that venv);
#   - llama.cpp at LLAMA_COMMIT, the commit that the Rust crate llama-cpp-sys-2 =0.1.161 vendors
#     (mobile/native/Cargo.toml), so the converted file matches the runtime in the app.
#
# Output in <out dir>:
#   detector-backbone.gguf     the Qwen3.5 backbone, QUANT with EMBED token embeddings
#   detector-head.safetensors  the span head and the policy prefix (export_mobile.py)
#   detector-meta.json         the pinned model and policy, and the settings
#   detector-fixture.json      texts with the spans the Python model finds
#   LICENSE, NOTICE            the model's license and notice (Apache-2.0)
#   MODIFICATIONS.txt          what this build changed
#   SHA256SUMS
set -euo pipefail

out="${1:?out dir}"
work="${2:?work dir}"
root="$(cd "$(dirname "$0")/../.." && pwd)"
PYTHON="${PYTHON:-python3}"
LLAMA_COMMIT=d81235049384534c167caea52b85a694f6103d14
QUANT=Q3_K_M
EMBED=q2_K
mkdir -p "$out" "$work"

echo "model: download and check"
"$PYTHON" - "$root/scripts/detector/model-manifest.json" "$work/model" <<'EOF'
import hashlib, json, sys, urllib.request
from pathlib import Path
manifest, dst = json.load(open(sys.argv[1])), Path(sys.argv[2])
dst.mkdir(parents=True, exist_ok=True)
for name, want in manifest["files"].items():
    url = f"https://huggingface.co/{manifest['model']}/resolve/{manifest['revision']}/{name}"
    path = dst / name
    with urllib.request.urlopen(url) as r, open(path, "wb") as f:
        while chunk := r.read(1 << 20):
            f.write(chunk)
    got = hashlib.sha256(path.read_bytes()).hexdigest()
    if got != want:
        sys.exit(f"{name}: SHA-256 {got}, want {want}")
EOF

echo "export: span head, policy prefix, fixture, bfloat16 backbone"
(cd "$root/scripts/detector" && PYTHONPATH=. "$PYTHON" export_mobile.py --model "$work/model" --out "$work/export")

echo "llama.cpp at $LLAMA_COMMIT"
if [ ! -d "$work/llama.cpp/.git" ]; then
  git clone -q --filter=blob:none https://github.com/ggml-org/llama.cpp "$work/llama.cpp"
fi
git -C "$work/llama.cpp" checkout -q "$LLAMA_COMMIT"
cmake -S "$work/llama.cpp" -B "$work/llama-build" -DCMAKE_BUILD_TYPE=Release -DGGML_CCACHE=OFF \
  -DLLAMA_CURL=OFF -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF -DLLAMA_BUILD_SERVER=OFF >/dev/null
cmake --build "$work/llama-build" --target llama-quantize -j "$(nproc 2>/dev/null || echo 2)" >/dev/null

echo "convert: Q8_0 without the MTP layer the detector has no weights for"
PYTHONPATH="$work/llama.cpp/gguf-py" "$PYTHON" "$work/llama.cpp/convert_hf_to_gguf.py" "$work/export/backbone" \
  --no-mtp --outtype q8_0 --outfile "$work/backbone-q8_0.gguf"

echo "quantize: $QUANT, token embeddings $EMBED"
"$work/llama-build/bin/llama-quantize" --allow-requantize --token-embedding-type "$EMBED" \
  "$work/backbone-q8_0.gguf" "$out/detector-backbone.gguf" "$QUANT" >/dev/null

cp "$work/export/detector-head.safetensors" "$work/export/detector-meta.json" "$work/export/detector-fixture.json" "$out/"
cp "$work/model/LICENSE" "$work/model/NOTICE" "$out/"
cat > "$out/MODIFICATIONS.txt" <<EOF
This folder is derived from jungroo-ai/redefiner-0.8b at revision $("$PYTHON" -c "import json;print(json.load(open('$root/scripts/detector/model-manifest.json'))['revision'])"), licensed under the Apache License 2.0 (LICENSE, NOTICE).
Changes, made by scripts/detector/export_mobile.py and scripts/detector/build-mobile-model.sh:
- The int8 weights were expanded to bfloat16 and converted to GGUF with llama.cpp $LLAMA_COMMIT (convert_hf_to_gguf.py --no-mtp), then quantized to $QUANT with $EMBED token embeddings.
- The span and label heads were saved as float32, with the input embeddings of the pinned policy prefix and the label keys computed from it.
EOF
(cd "$out" && sha256sum detector-* LICENSE NOTICE MODIFICATIONS.txt > SHA256SUMS)
ls -l "$out"
