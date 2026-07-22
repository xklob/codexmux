#!/usr/bin/env bash
set -euo pipefail

repo_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_dir"

for required_command in go codex tmux; do
  if ! command -v "$required_command" >/dev/null 2>&1; then
    echo "codexmux: required command not found: $required_command" >&2
    exit 1
  fi
done

unformatted="$(gofmt -l .)"
if [[ -n "$unformatted" ]]; then
  echo "codexmux: gofmt is required for:" >&2
  echo "$unformatted" >&2
  exit 1
fi

go test ./...
go vet ./...

install_dir="${HOME}/.local/bin"
mkdir -p "$install_dir"
temporary_binary="$(mktemp "${install_dir}/.codexmux.XXXXXX")"
trap 'rm -f "$temporary_binary"' EXIT

version="$(git describe --tags --always --dirty 2>/dev/null || printf 'dev')"
commit="$(git rev-parse --short HEAD 2>/dev/null || printf 'unknown')"
go build -trimpath \
  -ldflags "-X codexmux/internal/buildinfo.Version=${version} -X codexmux/internal/buildinfo.Commit=${commit}" \
  -o "$temporary_binary" ./cmd/codexmux
chmod 0755 "$temporary_binary"
mv -f "$temporary_binary" "${install_dir}/codexmux"
trap - EXIT

echo "Installed ${install_dir}/codexmux"
