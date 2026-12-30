#!/usr/bin/env bash
# ci-macos.sh <base-ref> <head-ref>: print macos=true or macos=false for
# $GITHUB_OUTPUT. A PR into main leaves macOS to the merge queue, because hosted
# macOS runners are scarce. release-please's PR is checked on itself, with no
# queue run after it, so it keeps macOS.
set -euo pipefail

base=$1 head=$2

macos=true
if [ "$base" = main ]; then
  case "$head" in
    mergify/merge-queue/* | release-please--*) ;;
    *) macos=false ;;
  esac
fi
echo "macos=$macos"
