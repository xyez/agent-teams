#!/usr/bin/env bash
set -euo pipefail

hub_only=false
if [[ ${1:-} == --hub-only ]]; then
    hub_only=true
    shift
fi

repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo"
mkdir -p bin
release=$(mktemp -d "$repo/bin/.upgrade.XXXXXX")
trap 'rm -r -- "$release"' EXIT

go build -o "$release/" ./cmd/agt ./cmd/agt-hub ./cmd/agt-mcp
go test ./internal/store ./internal/hub

# Keep the installed controller available until the candidate passes its checks.
# The old CLI owns shutdown, including its current tmux ownership conventions.
if ! "$hub_only" && [[ -x bin/agt ]]; then
    bin/agt "$@" down
fi
for program in agt-hub agt-mcp agt; do
    mv -fT -- "$release/$program" "bin/$program"
done
if "$hub_only"; then
    bin/agt "$@" restart-hub
    bin/agt "$@" refresh-overviews
else
    bin/agt "$@" up
fi
