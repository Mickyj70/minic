#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || ! $1 =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-+][a-zA-Z0-9.-]+)?$ ]]; then
    echo 'Usage: release.sh VERSION (set GPG_KEY_ID to sign)' >&2
    exit 2
fi
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
version=$1
out="$root/dist/$version"
mkdir -p "$out"
for target in darwin/arm64 linux/amd64 linux/arm64; do
    os=${target%/*}
    arch=${target#*/}
    name="minic-$version-$os-$arch"
    mkdir -p "$out/$name"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$out/$name/minic" .
    install -m 0644 LICENSE "$out/$name/LICENSE"
    install -m 0644 README.md CONTRIBUTING.md RELEASING.md "$out/$name/"
    install -m 0644 BENCHMARKS.md "$out/$name/BENCHMARKS.md"
    mkdir -p "$out/$name/examples/postgres"
    cp examples/postgres/compose.yaml "$out/$name/examples/postgres/"
    tar -czf "$out/$name.tar.gz" -C "$out" "$name"
done
cd "$out"
shasum -a 256 minic-"$version"-*.tar.gz > SHA256SUMS
if [[ -n ${GPG_KEY_ID:-} ]]; then
    gpg --local-user "$GPG_KEY_ID" --armor --detach-sign SHA256SUMS
fi
