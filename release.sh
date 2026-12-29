#!/usr/bin/env bash
# Build from a single committed tree; no network access or tag creation.
set -euo pipefail
cd "$(dirname "$0")"
export GOWORK=off GOPROXY=off CGO_ENABLED=0 COPYFILE_DISABLE=1
unset GOOS GOARCH GOFLAGS
rev=$(git rev-parse --verify HEAD)
if ! git diff --quiet "$rev" --; then
  echo 'Commit or stash tracked changes before building a release.' >&2
  exit 1
fi
if command -v sha256sum >/dev/null; then
  checksum=(sha256sum)
else
  checksum=(shasum -a 256)
fi
mkdir -p bin
root=$(pwd -P)
stage=$(mktemp -d "$root/bin/.release.XXXXXXXX")
cleanup() {
  case "$stage" in "$root"/bin/.release.????????) rm -rf -- "${stage:?}" ;; esac
}
trap cleanup EXIT
mkdir "$stage/src" "$stage/packages"
git archive "$rev" | tar -xf - -C "$stage/src"
cd "$stage/src"
build=(go build -mod=vendor -trimpath -buildvcs=false -ldflags='-s -w')
"${build[@]}" -o "$stage/version-check" ./cmd/kwdb-mcp-server
version=$("$stage/version-check" --version)
version=${version#KWDB MCP Server }
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo 'Expected a stable vMAJOR.MINOR.PATCH version.' >&2
  exit 1
fi
if git -C "$root" show-ref --verify --quiet "refs/tags/$version" && [[ $(git -C "$root" rev-parse "refs/tags/$version^{commit}") != "$rev" ]]; then
  echo "Local tag $version points to a different commit." >&2
  exit 1
fi
out="$root/bin/$version"
if [[ -e $out || -L $out ]]; then
  echo "Output already exists: $out. Move it aside before rebuilding." >&2
  exit 1
fi
for platform in windows-amd64 darwin-arm64 darwin-amd64 linux-amd64 linux-arm64; do
  name="kwdb-mcp-server-$version-$platform"
  dir="$stage/$name"
  mkdir "$dir"
  exe=kwdb-mcp-server
  if [[ $platform == windows-* ]]; then exe+=.exe; fi
  echo "Building $name"
  GOOS=${platform%-*} GOARCH=${platform#*-} "${build[@]}" -o "$dir/$exe" ./cmd/kwdb-mcp-server
  cp README.md README_zh.md LICENSE NOTICE.txt "$dir/"
  mkdir "$dir/docs"
  cp docs/configuration{,_en}.md docs/integrate-llm-agent{,_en}.md docs/troubleshooting{,_en}.md "$dir/docs/"
  if [[ $platform == windows-* ]]; then
    (cd "$stage" && zip -q -X -r "packages/$name.zip" "$name")
  else
    tar -czf "$stage/packages/$name.tar.gz" -C "$stage" "$name"
  fi
done
cd "$stage/packages"
"${checksum[@]}" *.zip *.tar.gz > SHA256SUMS.txt
"${checksum[@]}" -c SHA256SUMS.txt
cd "$root"
mv "$stage/packages" "$out"
echo "Built $version from $rev in $out"
