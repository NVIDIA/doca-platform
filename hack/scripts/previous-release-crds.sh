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

# Copies the CRDs of the previous DPF release into PREVIOUS_RELEASE_CRDS_DIR,
# for the CRD upgrade test (test/crdupgrade). It reads them from git, so the
# repository doesn't keep a copy.

set -euo pipefail

# Mandatory environment variables
: "${PREVIOUS_RELEASE_CRDS_DIR:?env not set}"

# Optional environment variables with defaults
: "${PREVIOUS_RELEASE_ORIGIN:=origin}"
: "${PREVIOUS_RELEASE_CRDS_SOURCE_DIR:=deploy/charts/dpf-operator/templates/crds}"

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/scripts/lib/crd-release.sh
source "$script_dir/lib/crd-release.sh"

# Remove an earlier copy first, so a failed run leaves no stale CRDs behind.
rm -rf "$PREVIOUS_RELEASE_CRDS_DIR"

# PREVIOUS_RELEASE_REF defaults to the release branch before the branch under
# test: the MR's target branch, else the pipeline's branch, else main.
if [ -z "${PREVIOUS_RELEASE_REF:-}" ]; then
	target="${CI_MERGE_REQUEST_TARGET_BRANCH_NAME:-${CI_COMMIT_BRANCH:-main}}"
	# Topic branches, including stacked MR targets, use main's release baseline.
	if [[ "$target" != main && ! "$target" =~ ^release-v[0-9]+\.[0-9]+$ ]]; then
		target=main
	fi
	PREVIOUS_RELEASE_REF="$(resolve_previous_release_branch "$target" "$PREVIOUS_RELEASE_ORIGIN")"
	: "${PREVIOUS_RELEASE_REF:?no release branch before $target on $PREVIOUS_RELEASE_ORIGIN; set PREVIOUS_RELEASE_REF}"
fi

# Fetch into FETCH_HEAD, as crd-validation.sh does, so no local branch changes.
git fetch --quiet "$PREVIOUS_RELEASE_ORIGIN" "$PREVIOUS_RELEASE_REF"
previous_sha="$(git rev-parse FETCH_HEAD)"

# List the files first, so set -e stops the script if git fails.
files="$(git ls-tree --name-only "$previous_sha" "$PREVIOUS_RELEASE_CRDS_SOURCE_DIR/")"
if [ -z "$files" ]; then
	echo "no files in $PREVIOUS_RELEASE_CRDS_SOURCE_DIR at $PREVIOUS_RELEASE_REF" >&2
	exit 1
fi
mkdir -p "$PREVIOUS_RELEASE_CRDS_DIR"
while IFS= read -r file; do
	git show "$previous_sha:$file" > "$PREVIOUS_RELEASE_CRDS_DIR/$(basename "$file")"
done <<< "$files"
# The test prints this, so a failure names the release it upgraded from.
echo "$PREVIOUS_RELEASE_REF $previous_sha" > "$PREVIOUS_RELEASE_CRDS_DIR/SOURCE.txt"
echo "ℹ️ Copied the CRDs of $PREVIOUS_RELEASE_REF ($previous_sha) to $PREVIOUS_RELEASE_CRDS_DIR"
