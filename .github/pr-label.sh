#!/usr/bin/env bash
#
# Maps a Conventional Commit pull request title to the labels release
# drafter reads for categories and version resolution, printing one per
# line. No output means no label applies.
#
# This lives outside the workflow so it can be exercised directly:
#
#     .github/pr-label.sh 'fix(core)!: Keep a real failure that is joined with a skip'
#     .github/pr-label.sh --all
#
# Labelling was release drafter's own job until its v7 release, which
# forces dry-run mode whenever the ref is a pull request's ephemeral
# merge commit — every label write was silently discarded, and with no
# labels every draft resolved to a patch however much had changed. Doing
# it here is one fewer thing that can fail quietly, and one fewer
# third-party action holding a write token on pull request events.
set -euo pipefail

# Every label a title can give, so the workflow can take off those a
# retitled pull request no longer earns. Keep it in step with the rules
# below.
if [[ ${1-} == --all ]]; then
	printf '%s\n' breaking feature fix test documentation chore
	exit 0
fi

title=${1?usage: pr-label.sh <pull request title> | pr-label.sh --all}

# The breaking marker, for a change a working tool has to act on, raises
# the minor. From v1.0.0 such a change is one the README's Stability
# section allows in a minor release, as an incompatible API change fails
# CI. Any type may carry it: "fix(core)!:" as readily as "feat!:".
if [[ $title =~ ^[[:alnum:]]+(\(.+\))?!: ]]; then
	echo breaking
fi

# One label per Conventional Commit type, matching however the title
# spells the rest: an optional scope, an optional breaking marker.
for rule in \
	'feat:feature' \
	'fix:fix' \
	'test:test' \
	'docs:documentation' \
	'build|ci|refactor|chore|style|perf:chore'; do
	types=${rule%:*}
	label=${rule##*:}

	if [[ $title =~ ^($types)(\(.+\))?!?: ]]; then
		echo "$label"
	fi
done
