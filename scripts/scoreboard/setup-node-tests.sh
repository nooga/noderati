#!/bin/bash
# setup-node-tests.sh - shallow, sparse checkout of nodejs/node's test/ tree
# at the tag matching the Node version noderati targets (scripts/scoreboard/
# NODE_TAG). The checkout goes to .nodetest/node (gitignored) unless
# NODETEST_DIR says otherwise. Idempotent: re-running brings an existing
# checkout to the pinned tag.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
tag="$(grep -v '^#' "$here/NODE_TAG" | head -1 | tr -d '[:space:]')"
dir="${NODETEST_DIR:-$root/.nodetest/node}"
repo="https://github.com/nodejs/node.git"

if [ ! -d "$dir/.git" ]; then
    mkdir -p "$dir"
    git -C "$dir" init --quiet
    git -C "$dir" remote add origin "$repo"
    git -C "$dir" sparse-checkout set --no-cone /test/ /LICENSE
fi
current="$(git -C "$dir" describe --tags --exact-match 2>/dev/null || true)"
if [ "$current" != "$tag" ]; then
    echo "fetching $repo $tag (depth 1, test/ only)..."
    git -C "$dir" fetch --quiet --depth 1 --filter=blob:none origin "refs/tags/$tag:refs/tags/$tag"
    git -C "$dir" checkout --quiet --detach "$tag"
fi

# Harness shim: see scripts/scoreboard/common-shim.js. Re-applied from a
# pristine test/common/index.js every run so edits to the shim take effect.
git -C "$dir" checkout --quiet -- test/common/index.js
cp "$here/common-shim.js" "$dir/test/common/noderati-shim.js"
awk 'done || $0 != "'"'"'use strict'"'"';" { print; next }
     { print; print "require('"'"'./noderati-shim'"'"');"; done = 1 }' \
    "$dir/test/common/index.js" > "$dir/test/common/index.js.tmp"
mv "$dir/test/common/index.js.tmp" "$dir/test/common/index.js"

echo "node tests: $dir ($(git -C "$dir" describe --tags))"
echo "  test/parallel:   $(ls "$dir"/test/parallel/test-*.js 2>/dev/null | wc -l | xargs) tests"
echo "  test/es-module:  $(ls "$dir"/test/es-module/test-*.*js 2>/dev/null | wc -l | xargs) tests"
echo "  test/sequential: $(ls "$dir"/test/sequential/test-*.js 2>/dev/null | wc -l | xargs) tests"
