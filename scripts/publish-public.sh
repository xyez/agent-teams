#!/usr/bin/env bash
# Export one committed snapshot, never the source branch's private history.
set -euo pipefail
export LC_ALL=C

usage() {
    echo "Usage: scripts/publish-public.sh [--dry-run] [--ref REF]" >&2
    exit 2
}

ref=main
dry_run=false
while (($#)); do
    case "$1" in
        --dry-run) dry_run=true ;;
        --ref) (($# >= 2)) || usage; ref=$2; shift ;;
        *) usage ;;
    esac
    shift
done

cd "$(git rev-parse --show-toplevel)"
source_tree=$(git rev-parse --verify --end-of-options "$ref^{tree}")
target=refs/heads/public
parent=$(git rev-parse --verify "$target^{commit}")
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export GIT_INDEX_FILE="$tmp/index"
git read-tree "$source_tree"
git ls-files -z -- docs/spike configs/public-deny.patterns | git update-index --force-remove -z --stdin

# Generic PCRE rules only. The reserved example domains are test fixtures.
deny='/(home|Users)/[^/[:space:]]+|feishu[.]cn'
deny+='|(^|[^0-9])(192[.]168|10[.][0-9]{1,3}|172[.](1[6-9]|2[0-9]|3[01]))[.]'
deny+='|[\w.%+-]+@(?!example[.](com|net|org|invalid)(?![\w.-]))[\w.-]+[.][a-z]{2,}'
deny+='|-----BEGIN ([A-Z0-9]+ )*PRIVATE KEY-----|AKIA[A-Z0-9]{16}|\b(gh[pousr]_|github_pat_|sk-)[\w-]{20,}'
deny+='|(api[_-]?key|token|secret|password)["\x27]?\s*[:=]\s*["\x27]?[\w./+=-]{16,}'

# Only a definite no-match (1) passes. Do not print sensitive contents.
check() {
    local status
    if "$@" > /dev/null; then
        echo "Privacy check failed: blocked path or file content." >&2
        exit 1
    else
        status=$?
        ((status == 1)) || exit "$status"
    fi
}
git ls-files -z > "$tmp/paths"
check grep -ziP "$deny" "$tmp/paths"
check git grep --cached -aiP -l -e "$deny" --

# Keep project-specific rules outside Git. One extended regex per line,
# case insensitive; ignore blank lines and comments.
rules=${AGT_PUBLIC_DENY_FILE:-configs/public-deny.patterns}
if [[ -n ${AGT_PUBLIC_DENY_FILE:-} || -e $rules ]]; then
    sed '/^[[:space:]]*#/d; /^[[:space:]]*$/d' -- "$rules" > "$tmp/rules"
    if [[ -s $tmp/rules ]]; then
        check grep -ziE -f "$tmp/rules" "$tmp/paths"
        check git grep --cached -aiE -l -f "$tmp/rules" --
    fi
fi
echo "Privacy check: 0 matches"
git diff --cached --stat "$parent" --
if $dry_run; then
    exit 0
fi

if git worktree list --porcelain | grep -Fx "branch $target" >/dev/null; then
    echo "Cannot update public while it is checked out." >&2
    exit 1
fi
tree=$(git write-tree)
if [[ $tree == "$(git rev-parse "$parent^{tree}")" ]]; then
    echo "Already up to date."
    exit 0
fi
commit=$(git commit-tree "$tree" -p "$parent" -m "Sync public snapshot")
git update-ref "$target" "$commit" "$parent"
echo "Updated local public branch: $commit (not pushed)"
