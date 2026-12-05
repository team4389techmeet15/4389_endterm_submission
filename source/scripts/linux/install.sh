#!/usr/bin/env bash
# Installs Verity for the current user (no root needed). Use PREFIX to change the target.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
prefix="${PREFIX:-$HOME/.local}"
bin_dir="$prefix/bin"
app_dir="$prefix/share/applications"

# Check runtime libraries before copying anything.
# Read the cache into a variable first: 'grep -q' in a pipe makes ldconfig die of SIGPIPE,
# which pipefail then reports as a failed match.
ldconfig_bin="$(command -v ldconfig || echo /sbin/ldconfig)"
cache="$("$ldconfig_bin" -p 2>/dev/null || true)"
missing=""
for lib in libgtk-3.so.0 libwebkit2gtk-4.1.so.0 libsecret-1.so.0; do
  case "$cache" in *"$lib"*) ;; *) missing="$missing $lib" ;; esac
done
if [ -n "$missing" ]; then
  echo "Missing runtime libraries:$missing" >&2
  echo "Debian/Ubuntu: sudo apt install libgtk-3-0 libwebkit2gtk-4.1-0 libsecret-1-0 gnome-keyring" >&2
  echo "Fedora:        sudo dnf install gtk3 webkit2gtk4.1 libsecret gnome-keyring" >&2
  exit 1
fi

# Remove an install made under the old name, so the menu does not show two entries.
# The data folder (AccessLayer under the XDG data directory) is kept and reused.
for old in "$bin_dir/accesslayer" "$app_dir/accesslayer.desktop"; do
  if [ -f "$old" ]; then rm -f "$old"; echo "Removed old $old"; fi
done

mkdir -p "$bin_dir" "$app_dir"
install -m 0755 "$here/verity" "$bin_dir/verity"
sed "s#@EXEC@#$bin_dir/verity#" "$here/verity.desktop" > "$app_dir/verity.desktop"
chmod 0644 "$app_dir/verity.desktop"
command -v update-desktop-database >/dev/null && update-desktop-database "$app_dir" 2>/dev/null || true
echo "Installed to $bin_dir/verity"
case ":$PATH:" in *":$bin_dir:"*) ;; *) echo "Note: add $bin_dir to PATH to run 'verity' from a terminal." ;; esac
