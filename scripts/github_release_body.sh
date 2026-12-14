#!/bin/sh
# github_release_body.sh TAG COMMIT: print the body of the GitHub release
# page for a version tag (the layout of the v26.11.4 and v26.12.0 pages):
# the archives on GitHub and on the two mainland sources, how to verify
# and install them, the handbooks and the release commit. The summary is
# the intro paragraph of docs-en/releases/TAG.md, so the page and the
# notes say the same thing. The intro must not hold relative links: they
# resolve against the notes page, not this one, so the script refuses them
# instead of printing a broken link.
set -eu
if [ $# -ne 2 ] || [ -z "$1" ] || [ -z "$2" ]; then
  echo "usage: $0 TAG COMMIT" >&2
  exit 2
fi
tag=$1
commit=$2
version=${tag#v}
repo=https://github.com/flitai-io/gpuworks
dl=$repo/releases/download/$tag
oss=https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/releases/$tag
obs=https://gpuworks-dl.obs.cn-east-3.myhuaweicloud.com/releases/$tag
notes=docs-en/releases/$tag.md
test -f "$notes" || { echo "missing $notes" >&2; exit 1; }
# The intro: the first paragraph after the "Released ..." line.
intro=$(awk 'NR > 2 && /^## / { exit } NR > 3 && NF { printf "%s%s", sep, $0; sep = " " } NR > 3 && !NF && sep { exit }' "$notes")
test -n "$intro" || { echo "no intro paragraph in $notes" >&2; exit 1; }
relative=$(printf '%s' "$intro" | grep -oE '\]\([^)]*\)' | grep -vE '^\]\(https?://' || true)
if [ -n "$relative" ]; then
  echo "the intro of $notes has relative links, which break on the release page: $relative" >&2
  exit 1
fi
# The notes say "the upgrade notes below"; on this page they are one link away.
intro=$(printf '%s' "$intro" | sed 's/the upgrade notes below/the upgrade notes/')

printf 'GPUWorks %s\n\n' "$version"
printf 'Prebuilt control-plane packages for Linux and macOS. Download the archive matching your operating system and CPU architecture, plus [SHA256SUMS](%s/SHA256SUMS).\n\n' "$dl"
printf '%s See the [release notes](%s/blob/%s/docs-en/releases/%s.md) ([中文](%s/blob/%s/docs/releases/%s.md)).\n\n' "$intro" "$repo" "$tag" "$tag" "$repo" "$tag" "$tag"
printf '| Platform | GitHub | 阿里云 OSS（中国大陆） | 华为云 OBS（中国大陆） |\n| --- | --- | --- | --- |\n'
for row in "Linux x86_64:linux-amd64" "Linux ARM64:linux-arm64" "macOS Intel:darwin-amd64" "macOS Apple Silicon:darwin-arm64"; do
  name=${row%%:*}
  f=gpuworks-$tag-${row#*:}.tar.gz
  printf '| %s | [%s](%s/%s) | [%s](%s/%s) | [%s](%s/%s) |\n' "$name" "$f" "$dl" "$f" "$f" "$oss" "$f" "$f" "$obs" "$f"
done
cat <<BODY

### Verify and install

From the directory containing the downloaded archive and \`SHA256SUMS\`, verify the matching archive before extracting it:

\`\`\`bash
# Linux
sha256sum -c SHA256SUMS --ignore-missing

# macOS: compare the output with the matching entry in SHA256SUMS
shasum -a 256 gpuworks-$tag-darwin-arm64.tar.gz
\`\`\`

For a new installation (Linux x86_64 example):

\`\`\`bash
tar -xzf gpuworks-$tag-linux-amd64.tar.gz
cd gpuworks-$tag-linux-amd64
./gpuworks install
\`\`\`

For an existing installation, follow the [offline upgrade instructions]($repo/blob/$tag/docs-en/how-to/install-server.md#offline-upgrade).

[Installation guide]($repo/blob/$tag/docs-en/how-to/install-server.md) · [中文安装与升级指南]($repo/blob/$tag/docs/how-to/install-server.md)

User handbooks for this release: [English PDF]($dl/gpuworks-$tag-en.pdf) · [中文 PDF]($dl/gpuworks-$tag-zh.pdf).

Release commit: \`$commit\`.
BODY
