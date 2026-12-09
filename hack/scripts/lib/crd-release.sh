#!/usr/bin/env bash

#  2026 NVIDIA CORPORATION & AFFILIATES
#
#  Licensed under the Apache License, Version 2.0 (the License);
#  you may not use this file except in compliance with the License.
#  You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
#  Unless required by applicable law or agreed to in writing, software
#  distributed under the License is distributed on an AS IS BASIS,
#  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#  See the License for the specific language governing permissions and
#  limitations under the License.

# Shared release lookup for schema comparison and stored-object upgrade tests.

# Resolves to the release branch immediately before $CI_MERGE_REQUEST_TARGET_BRANCH_NAME:
#   - target == main         -> the newest release-vX.Y branch
#   - target == release-vX.Y -> the release-vX.Y branch immediately before it
#   - the oldest release branch that exists, or anything else -> prints nothing
resolve_previous_release_branch() {
	local target="$1" git_origin="${2:-origin}" branches base
	branches="$(git ls-remote --heads --refs "$git_origin" \
		| awk '{print $2}' \
		| sed 's#refs/heads/##' \
		| grep -E '^release-v[0-9]+\.[0-9]+$' \
		| sort -V || true)"
	[ -z "$branches" ] && return 0

	if [ "$target" = "main" ]; then
		echo "$branches" | tail -n1
		return 0
	fi

	base="$(echo "$branches" | grep -B1 -Fx "$target" | head -n1 || true)"
	[ "$base" = "$target" ] && return 0
	echo "$base"
}

# Resolves the latest stable release tag: the highest vX.Y.Z tag on
# CRDIFY_ORIGIN, excluding pre-releases (-rc/-beta/-alpha) and any other
# non-semver tags.
resolve_latest_stable_tag() {
	local git_origin="${1:-origin}"
	git ls-remote --tags --refs "$git_origin" \
		| awk '{print $2}' \
		| sed 's#refs/tags/##' \
		| grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' \
		| sort -V \
		| tail -n1 || true
}

# Resolves the release branch of the second-newest entry in
# docs/public/release-notes. The newest entry is written ahead of its release
# branch being cut (it documents the release currently in progress on main),
# so the second-newest is the latest release branch that actually exists.
# Only used locally when neither CRDIFY_BASE_REF nor
# CI_MERGE_REQUEST_TARGET_BRANCH_NAME is set; falls back to
# resolve_latest_stable_tag otherwise, including when the derived branch
# doesn't actually exist on CRDIFY_ORIGIN.
resolve_latest_release_branch_from_docs() {
	local git_origin="$1" notes_dir="$2" versions second_latest branch
	versions="$(ls -1 "$notes_dir" 2> /dev/null \
		| grep -E '^v[0-9]+\.[0-9]+\.[0-9]+\.md$' \
		| sed -E 's/^v([0-9]+\.[0-9]+)\.[0-9]+\.md$/\1/' \
		| sort -V -u || true)"
	[ "$(echo "$versions" | wc -l)" -ge 2 ] || return 0

	second_latest="$(echo "$versions" | tail -n2 | head -n1)"
	branch="release-v${second_latest}"

	# Only trust the derived branch if it actually exists on the remote.
	if git ls-remote --heads --exit-code --refs "$git_origin" "$branch" > /dev/null 2>&1; then
		echo "$branch"
	fi
}
