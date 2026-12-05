#!/usr/bin/env bash
# Removes the program and menu entry. Your data stays in ~/.local/share/AccessLayer.
set -euo pipefail
prefix="${PREFIX:-$HOME/.local}"
rm -f "$prefix/bin/verity" "$prefix/share/applications/verity.desktop" \
  "$prefix/bin/accesslayer" "$prefix/share/applications/accesslayer.desktop"
echo "Removed. Your data remains in the AccessLayer folder under your XDG data directory (default ~/.local/share). Delete it by hand if you want."
