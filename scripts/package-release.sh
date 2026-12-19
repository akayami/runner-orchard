#!/bin/bash
# Build every Runner Orchard release bundle plus SHA256SUMS.
#   scripts/package-release.sh VERSION OUTDIR WINDOWS_TRAY_EXE
# Runs on macOS (the power helper needs Swift); the native Windows tray is
# built from the same commit on a Windows-hosted runner.
# Bundle contents come from `git archive HEAD`, so local configuration,
# credentials and ignored files can never leak into a release.
set -euo pipefail
version=${1:?usage: package-release.sh VERSION OUTDIR WINDOWS_TRAY_EXE}
out=${2:?usage: package-release.sh VERSION OUTDIR WINDOWS_TRAY_EXE}
windows_tray=${3:?usage: package-release.sh VERSION OUTDIR WINDOWS_TRAY_EXE}
[[ -f $windows_tray ]] || { echo "Windows tray binary is missing" >&2; exit 1; }
windows_tray=$(cd "$(dirname "$windows_tray")" && pwd)/$(basename "$windows_tray")
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || { echo "version must look like v1.2.3 or v1.2.3-rc.1" >&2; exit 1; }
[[ $(uname -s) == Darwin ]] || { echo "packaging needs macOS to build the power helper" >&2; exit 1; }
root=$(git rev-parse --show-toplevel)
cd "$root"
[[ -z $(git status --porcelain --untracked-files=no) ]] || { echo "working tree has uncommitted changes" >&2; exit 1; }
[[ ! -e $out ]] || { echo "$out already exists" >&2; exit 1; }
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export CGO_ENABLED=0 SOURCE_DATE_EPOCH
SOURCE_DATE_EPOCH=$(git log -1 --format=%ct)
ldflags="-s -w -X github.com/akayami/runner-orchard/internal/version.Version=$version"
common=(LICENSE THIRD_PARTY_NOTICES.md README.md SECURITY.md config docs)

bundle() { # os arch archive-format extra-paths...
  local os=$1 arch=$2 format=$3
  shift 3
  local name="runner-orchard-$version-$os-$arch"
  local dir="$work/$name"
  mkdir -p "$dir/bin"
  git archive --format=tar HEAD "${common[@]}" "$@" | tar -x -C "$dir"
  local exe=orchard
  [[ $os == windows ]] && exe=orchard.exe
  GOOS=$os GOARCH=$arch go build -trimpath -ldflags "$ldflags" -o "$dir/bin/$exe" ./cmd/orchard
  if [[ $os == windows ]]; then
    cp "$windows_tray" "$dir/bin/orchard-tray.exe"
  fi
  if [[ $os == darwin ]]; then
    local target=arm64-apple-macos12
    [[ $arch == amd64 ]] && target=x86_64-apple-macos12
    xcrun swiftc -swift-version 5 -O -target "$target" macos/ApplePower.swift -o "$dir/bin/runner-orchard-power"
    rm -f "$dir"/macos/test_*.py
  fi
  echo "$version" > "$dir/VERSION"
  # Normalise timestamps so a rebuild of the same commit differs only in
  # compiler output, never in archive metadata.
  find "$dir" -exec touch -h -t "$(date -r "$SOURCE_DATE_EPOCH" +%Y%m%d%H%M.%S)" {} +
  if [[ $format == zip ]]; then
    (cd "$work" && zip -qrX "$out/$name.zip" "$name")
  else
    tar -C "$work" --uid 0 --gid 0 --uname root --gname wheel -czf "$out/$name.tar.gz" "$name"
  fi
  echo "packaged $name"
}

bundle darwin arm64 tar install.sh macos
bundle darwin amd64 tar install.sh macos
bundle linux amd64 tar linux
bundle linux arm64 tar linux
bundle windows amd64 zip windows

(cd "$out" && shasum -a 256 -- *.tar.gz *.zip > SHA256SUMS)
cat "$out/SHA256SUMS"
