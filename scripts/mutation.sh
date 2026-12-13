#!/usr/bin/env bash
# Mutation testing with Gremlins: mutate the code, rerun the tests, list what no test caught.
# Flags and exit codes: CONTRIBUTING.md, "Mutation testing".
#   scripts/mutation.sh ./internal/stats
#   scripts/mutation.sh --diff origin/main [--list]
#   scripts/mutation.sh --all --list
#   scripts/mutation.sh --out r.json ./internal/stats -- --mutant '<ID>'
set -euo pipefail

GREMLINS_VERSION=v0.8.0
BIN_DIR="${XDG_CACHE_HOME:-$HOME/.cache}/hydra/gremlins/$GREMLINS_VERSION"
# Left out of --diff and --all until #2154: its tests read os.Args, so none can be mapped.
SKIP='cmd/hydra'

diff_ref=""
out=""
list=""
all=""
pkgs=()
extra=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --diff) diff_ref="${2:?--diff needs a git ref}"; shift 2 ;;
    --out) out="${2:?--out needs a file}"; shift 2 ;;
    --list) list=1; shift ;;
    --all) all=1; shift ;;
    --) shift; extra=("$@"); break ;;
    -h | --help) sed -n '2,7p' "$0"; exit 0 ;;
    -*) echo "mutation.sh: unknown flag $1 (pass gremlins flags after --)" >&2; exit 2 ;;
    *) pkgs+=("$1"); shift ;;
  esac
done

if [[ ${#pkgs[@]} -eq 0 && -n $all ]]; then
  mod="$(go list -m)"
  while IFS= read -r dir; do
    pkgs+=("./$dir")
  done < <(go list ./internal/... ./cmd/... | sed -E "s#^$mod/((internal|cmd)/[^/]+).*#\1#" | sort -u | grep -v -x "$SKIP")
elif [[ ${#pkgs[@]} -eq 0 ]]; then
  if [[ -z $diff_ref ]]; then
    echo "mutation.sh: name a package, e.g. ./internal/stats, or pass --diff <ref> or --all" >&2
    exit 2
  fi
  # The same files gremlins --diff reads: working tree against the merge base, plus untracked.
  changed="$(git diff --name-only --diff-filter=d --merge-base "$diff_ref" -- 'cmd/*.go' 'internal/*.go')"
  changed+=$'\n'"$(git ls-files --others --exclude-standard -- 'cmd/*.go' 'internal/*.go')"
  while IFS= read -r dir; do
    [[ -n $dir && -d $dir ]] && pkgs+=("./$dir")
  done < <(printf '%s\n' "$changed" | grep -v -e '_test\.go$' -e '/testdata/' | sed 's|/[^/]*$||' | sort -u |
    awk 'root == "" || index($0, root "/") != 1 { print; root = $0 }' | grep -v -x "$SKIP" || true)
  if [[ ${#pkgs[@]} -eq 0 ]]; then
    echo "mutation.sh: no Go code to mutate changed since $diff_ref ($SKIP is skipped, #2154)"
    exit 0
  fi
fi

if [[ -n $list ]]; then
  printf '%s\n' "${pkgs[@]}"
  exit 0
fi

# go install checks the module against sum.golang.org. Gremlins needs Go 1.27 to
# build; auto fetches it even where setup-go set local. Tests still run on go.mod's.
if [[ ! -x $BIN_DIR/gremlins ]]; then
  GOTOOLCHAIN=auto GOBIN="$BIN_DIR" go install "github.com/go-gremlins/gremlins/cmd/gremlins@$GREMLINS_VERSION"
fi

args=(unleash --test-selection)
[[ -n $diff_ref ]] && args+=(--diff "$diff_ref")
[[ -n $out ]] && args+=(--output "$out")
printf 'mutation.sh: %s\n' "${pkgs[*]}"
exec "$BIN_DIR/gremlins" "${args[@]}" ${extra[@]+"${extra[@]}"} "${pkgs[@]}"
