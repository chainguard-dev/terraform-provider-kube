#!/usr/bin/env bash

# Copyright 2026 Chainguard, Inc.
# SPDX-License-Identifier: Apache-2.0

# Usage: verify-release-tag.sh TAG EXPECTED_SHA
#
# Fails unless the release tag TAG, read from the remote as refs/tags/TAG, and
# the checked-out HEAD are both EXPECTED_SHA, the commit the release workflow
# was triggered on. A bare name given to actions/checkout resolves to a branch
# before a tag, and anyone who can create branches can create one named after
# a release tag, so the build must never select its commit by name alone.
set -euo pipefail

tag=${1:-}
expected=${2:-}

if [[ ! "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "::error::release tag '$tag' is not of the form vMAJOR.MINOR.PATCH" >&2
  exit 1
fi
if [[ ! "$expected" =~ ^[0-9a-f]{40}$ ]]; then
  echo "::error::expected commit '$expected' is not a full SHA" >&2
  exit 1
fi

# The tag may have been created on the remote after this checkout, and a stale
# local copy must not stand in for it, so fetch exactly the tag ref, replacing
# any local one.
git fetch --quiet --no-tags --force origin "+refs/tags/$tag:refs/tags/$tag"

tagged=$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}" || true)
head=$(git rev-parse --verify HEAD)

if [[ "$tagged" != "$expected" ]]; then
  echo "::error::refs/tags/$tag is at '${tagged:-missing}', not the workflow commit $expected" >&2
  exit 1
fi
if [[ "$head" != "$expected" ]]; then
  echo "::error::the build worktree is at $head, not the workflow commit $expected" >&2
  exit 1
fi
echo "refs/tags/$tag and HEAD are both $expected"
