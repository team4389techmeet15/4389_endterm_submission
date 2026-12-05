Verity for Linux

Install (no root needed):
  ./install.sh

Run:
  verity             (or open "Verity" from your application menu)

Needs these system packages:
  Debian/Ubuntu: libgtk-3-0 libwebkit2gtk-4.1-0 libsecret-1-0 gnome-keyring
  Fedora:        gtk3 webkit2gtk4.1 libsecret gnome-keyring

Secrets are kept in your desktop keyring (Secret Service: GNOME Keyring, KWallet or
KeePassXC). Without a running keyring the app starts but cannot save API keys.

Data folder: ~/.local/share/AccessLayer (or $XDG_DATA_HOME/AccessLayer)
Uninstall:   ./uninstall.sh
Use test accounts and a test network only.
