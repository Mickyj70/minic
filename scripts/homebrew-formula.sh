#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ! $1 =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo 'Usage: homebrew-formula.sh VERSION SHA256SUMS' >&2
    exit 2
fi

version=$1
archive="minic-$version-darwin-arm64.tar.gz"
digest=$(awk -v name="$archive" '$2 == name {print $1}' "$2")
if [[ ! $digest =~ ^[0-9a-f]{64}$ ]]; then
    echo "Expected exactly one SHA-256 for $archive" >&2
    exit 1
fi

cat <<FORMULA
class Minic < Formula
  desc "Run Compose projects with rootless Podman"
  homepage "https://github.com/Mickyj70/minic"
  url "https://github.com/Mickyj70/minic/releases/download/$version/$archive"
  version "${version#v}"
  sha256 "$digest"
  license "Apache-2.0"

  depends_on :macos
  depends_on arch: :arm64
  depends_on "podman"

  def install
    bin.install "minic"
    pkgshare.install "examples"
  end

  test do
    assert_equal "minic $version", shell_output("#{bin}/minic --version").strip
  end
end
FORMULA
