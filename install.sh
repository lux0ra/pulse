#!/usr/bin/env sh
set -eu

REPO="lux0ra/pulse"
INSTALL_DIR="${PULSE_INSTALL_DIR:-/usr/local/bin}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "$OS" in
  darwin|linux) ;;
  *) echo "Unsupported OS: $OS" >&2; exit 1 ;;
esac

case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

VERSION="${PULSE_VERSION:-}"
if [ -z "$VERSION" ]; then
  VERSION="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p' | head -n 1)"
fi
if [ -z "$VERSION" ]; then
  echo "Could not determine latest version for ${REPO}" >&2
  exit 1
fi
VERSION="${VERSION#v}"

ARCHIVE="pulse_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/v${VERSION}"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Downloading pulse v${VERSION} (${OS}/${ARCH})..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMPDIR}/checksums.txt"

EXPECTED="$(grep " ${ARCHIVE}$" "${TMPDIR}/checksums.txt" | awk '{print $1}')"
if [ -n "$EXPECTED" ]; then
  if command -v sha256sum >/dev/null 2>&1; then
    ACTUAL="$(sha256sum "${TMPDIR}/${ARCHIVE}" | awk '{print $1}')"
  else
    ACTUAL="$(shasum -a 256 "${TMPDIR}/${ARCHIVE}" | awk '{print $1}')"
  fi
  if [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "Checksum mismatch for ${ARCHIVE}" >&2
    exit 1
  fi
fi

tar -xzf "${TMPDIR}/${ARCHIVE}" -C "${TMPDIR}"

if [ -w "$INSTALL_DIR" ]; then
  install -m 0755 "${TMPDIR}/pulse" "${INSTALL_DIR}/pulse"
else
  sudo install -m 0755 "${TMPDIR}/pulse" "${INSTALL_DIR}/pulse"
fi

echo "Installed pulse v${VERSION} to ${INSTALL_DIR}/pulse"
"${INSTALL_DIR}/pulse" --version
