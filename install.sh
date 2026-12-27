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
  VERSION="$(curl --proto '=https' --tlsv1.2 -fsSL "https://api.github.com/repos/${REPO}/releases/latest" | sed -n 's/.*"tag_name": *"v*\([^"]*\)".*/\1/p' | head -n 1)"
fi
VERSION="${VERSION#v}"
case "$VERSION" in
  ''|*[!0-9A-Za-z.-]*)
    echo "Could not determine valid version for ${REPO}: '${VERSION}'" >&2
    exit 1
    ;;
esac

ARCHIVE="pulse_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/v${VERSION}"

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT INT TERM HUP

echo "Downloading pulse v${VERSION} (${OS}/${ARCH})..."
curl --proto '=https' --tlsv1.2 -fsSL "${BASE_URL}/${ARCHIVE}" -o "${WORK_DIR}/${ARCHIVE}"
curl --proto '=https' --tlsv1.2 -fsSL "${BASE_URL}/checksums.txt" -o "${WORK_DIR}/checksums.txt"

EXPECTED="$(awk -v file="$ARCHIVE" '{ gsub(/\r$/, ""); name=$2; sub(/^\*/, "", name); if (NF == 2 && name == file) { print tolower($1); exit } }' "${WORK_DIR}/checksums.txt")"
if [ -z "$EXPECTED" ] || [ "${#EXPECTED}" -ne 64 ]; then
  echo "Error: valid SHA-256 checksum for ${ARCHIVE} not found in checksums.txt" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "${WORK_DIR}/${ARCHIVE}" | awk '{print tolower($1)}')"
else
  ACTUAL="$(shasum -a 256 "${WORK_DIR}/${ARCHIVE}" | awk '{print tolower($1)}')"
fi
if [ "$EXPECTED" != "$ACTUAL" ]; then
  echo "Checksum mismatch for ${ARCHIVE} (expected ${EXPECTED}, got ${ACTUAL})" >&2
  exit 1
fi

tar -xzf "${WORK_DIR}/${ARCHIVE}" -C "${WORK_DIR}"
if [ ! -f "${WORK_DIR}/pulse" ] || [ -L "${WORK_DIR}/pulse" ]; then
  echo "Error: extracted pulse binary is missing or not a regular file" >&2
  exit 1
fi

if [ ! -d "$INSTALL_DIR" ]; then
  mkdir -p "$INSTALL_DIR" 2>/dev/null || sudo mkdir -p "$INSTALL_DIR"
fi

if [ -w "$INSTALL_DIR" ]; then
  install -m 0755 "${WORK_DIR}/pulse" "${INSTALL_DIR}/pulse"
else
  sudo install -m 0755 "${WORK_DIR}/pulse" "${INSTALL_DIR}/pulse"
fi

echo "Installed pulse v${VERSION} to ${INSTALL_DIR}/pulse"
"${INSTALL_DIR}/pulse" --version
