#!/usr/bin/env bash
# shellcheck disable=SC2016 # backticks in messages and test patterns are literal
# PreToolUse hook (Edit|Write): the first time in a session each agent (the main
# one, and each subagent) writes a .go file in a project that requires
# github.com/piprim/mmw, refuse that one write and tell it to load the
# hexago-ddd skill. Any failure ends silent, exit 0.
# Usage: hexago-ddd-remind.sh [--also <skill>] [--self-test]
set -u
export LC_ALL=C

SELF=${BASH_SOURCE[0]}
also=""
selftest=0
while [ $# -gt 0 ]; do
  case $1 in
    --also) also=${2:-}; shift ;;
    --self-test) selftest=1 ;;
  esac
  shift
done

# Normalise an absolute path as text: drop "." segments, ".." removes the previous one.
norm() {
  local IFS=/ seg
  local -a out=()
  set -f
  for seg in $1; do
    case $seg in
      '' | .) ;;
      ..) [ ${#out[@]} -gt 0 ] && unset 'out[${#out[@]}-1]' ;;
      *) out+=("$seg") ;;
    esac
  done
  set +f
  [ ${#out[@]} -gt 0 ] || { printf /; return; }
  printf '/%s' "${out[*]}"
}

# True when go.mod $1 has a real requirement of github.com/piprim/mmw.
requires_mmw() {
  awk '
    { sub(/\r$/, ""); sub(/\/\/.*/, "") }
    $1 == "require" && $2 == "(" { inreq = 1; next }
    inreq && $1 == ")" { inreq = 0; next }
    inreq && $1 == "github.com/piprim/mmw" && $2 ~ /^v/ { found = 1 }
    !inreq && $1 == "require" && $2 == "github.com/piprim/mmw" && $3 ~ /^v/ { found = 1 }
    END { exit !found }
  ' "$1" 2>/dev/null
}

main() {
  command -v jq >/dev/null 2>&1 || exit 0
  local in sid cwd fp aid
  in=$(cat 2>/dev/null) || exit 0
  [ -n "$in" ] || exit 0
  IFS=$'\x1f' read -r sid cwd fp aid < <(printf '%s' "$in" | jq -r '
    [(.session_id // "" | tostring), (.cwd // "" | tostring), (.tool_input.file_path // "" | tostring), (.agent_id // "" | tostring)]
    | join("\u001f")' 2>/dev/null) || true
  sid=${sid//[^A-Za-z0-9_-]/}
  aid=${aid//[^A-Za-z0-9_-]/}
  [ -n "$fp" ] && [ -n "$sid" ] || exit 0

  # 2. absolute, normalised as text
  case $fp in
    /*) ;;
    *) [ -n "$cwd" ] || exit 0; fp=$cwd/$fp ;;
  esac
  fp=$(norm "$fp")

  # 3. only .go files
  case ${fp##*/} in *.go) ;; *) exit 0 ;; esac

  # 4. nearest existing go.mod, walking up as text
  local d=${fp%/*}
  [ -n "$d" ] || d=/
  while [ ! -f "${d%/}/go.mod" ]; do
    [ "$d" = / ] && exit 0
    d=${d%/*}
    [ -n "$d" ] || d=/
  done

  # 5. it must require mmw
  requires_mmw "${d%/}/go.mod" || exit 0

  # 6. skip docs/website/web below the module root
  local rel=${fp#"${d%/}"/} seg
  local IFS=/
  set -f
  for seg in $rel; do
    case $seg in docs | website | web) exit 0 ;; esac
  done
  set +f
  IFS=$' \t\n'

  # 6b. the plugin's copy yields to a copy the project registers itself
  # (both would race on one marker, and only the project's can name --also)
  if [ -n "${CLAUDE_PLUGIN_ROOT:-}" ]; then
    local pd=${CLAUDE_PROJECT_DIR:-$cwd}
    [ -z "$pd" ] || [ ! -f "${pd%/}/.claude/hooks/hexago-ddd-remind.sh" ] || exit 0
  fi

  # 7-8. marker folder: ours, a real directory, mode 700
  local md=${HEXAGO_DDD_MARKER_DIR:-${XDG_RUNTIME_DIR:-${TMPDIR:-/tmp}}/mmw-hooks-$(id -u)}
  md=${md%/}
  (umask 077; mkdir -p "$md") 2>/dev/null
  [ -d "$md" ] && [ -O "$md" ] && [ ! -L "$md" ] || exit 0

  # 9. first write of the session (of the agent, for a subagent): create the marker atomically, then refuse
  local mk=$md/hexago-ddd-$sid
  [ -z "$aid" ] || mk=$mk.$aid
  [ -e "$mk" ] && exit 0
  (set -C; : >"$mk") 2>/dev/null || exit 0

  # 10. refusal
  local skills='`hexago-ddd`'
  [ -n "${CLAUDE_PLUGIN_ROOT:-}" ] && skills='`mmw:hexago-ddd`'
  [ -n "$also" ] && skills="$skills and \`$also\`"
  jq -nc --arg reason "This project is built with mmw: Go here follows the hexago-ddd rules. Load the skill $skills now, then make this write again. If it is already loaded in this session, make the write again as is." \
    '{hookSpecificOutput:{hookEventName:"PreToolUse",permissionDecision:"deny",permissionDecisionReason:$reason}}'
  exit 0
}

self_test() {
  command -v jq >/dev/null 2>&1 || { echo "FAIL jq is needed"; return 1; }
  local T fails=0 n=0 M OUT RC bash_bin=$BASH
  T=$(mktemp -d) || return 1
  trap 'rm -rf "$T"' RETURN
  local GOMOD="module example.com/p

go 1.22

require github.com/piprim/mmw v0.1.0
"

  proj() { mkdir -p "$1"; printf '%s' "${2:-$GOMOD}" >"$1/go.mod"; }
  js() { jq -nc --arg s "$1" --arg f "$2" --arg c "${3:-}" '{session_id:$s,cwd:$c,tool_input:{file_path:$f}}'; }
  # run JSON [ENV=VAL...]: fresh marker folder per case unless M is preset
  run() {
    local json=$1; shift
    OUT=$(printf '%s' "$json" | env -u CLAUDE_PLUGIN_ROOT -u CLAUDE_PROJECT_DIR HEXAGO_DDD_MARKER_DIR="$M" "$@" "$bash_bin" "$SELF" ${ARGS[@]+"${ARGS[@]}"})
    RC=$?
  }
  fresh() { M=$T/m$((++n)); ARGS=(); }
  ok() { echo "ok $1"; }
  bad() { echo "FAIL $1"; fails=$((fails + 1)); }
  deny() { # name [grep pattern]
    if [ "$RC" = 0 ] && jq -e '.hookSpecificOutput.permissionDecision == "deny"' <<<"$OUT" >/dev/null 2>&1 \
      && { [ -z "${2:-}" ] || grep -qF -- "$2" <<<"$OUT"; }; then ok "$1"; else bad "$1"; fi
  }
  silent() { if [ "$RC" = 0 ] && [ -z "$OUT" ]; then ok "$1"; else bad "$1"; fi; }

  proj "$T/p1"
  mkdir -p "$T/p1/internal"
  fresh; run "$(js s1 "$T/p1/internal/x.go")"; deny "one-line require refuses, names hexago-ddd" '`hexago-ddd`'
  if [ "$(stat -c %a "$M" 2>/dev/null || stat -f %Lp "$M" 2>/dev/null)" = 700 ]; then ok "marker folder is mode 700"; else bad "marker folder is mode 700"; fi
  run "$(js s1 "$T/p1/internal/x.go")"; silent "same session, second call is silent"

  proj "$T/p2" "module x

require (
	golang.org/x/text v0.1.0
	github.com/piprim/mmw v0.2.0
)
"
  fresh; run "$(js s "$T/p2/x.go")"; deny "require block refuses"
  proj "$T/p3" "module x

require github.com/piprim/mmw v0.2.0 // indirect
"
  fresh; run "$(js s "$T/p3/x.go")"; deny "// indirect refuses"
  proj "$T/p4" "module github.com/piprim/mmw

tool github.com/piprim/mmw/cmd/mmw
"
  fresh; run "$(js s "$T/p4/x.go")"; silent "module and tool lines only are silent"
  proj "$T/p5" "module x

require golang.org/x/text v0.1.0
"
  fresh; run "$(js s "$T/p5/x.go")"; silent "go.mod without mmw is silent"
  printf 'module x\r\n\r\nrequire (\r\n\tgithub.com/piprim/mmw v0.2.0\r\n)\r\n' >"$T/crlf.mod"
  proj "$T/p6" "$(cat "$T/crlf.mod")"; cp "$T/crlf.mod" "$T/p6/go.mod"
  fresh; run "$(js s "$T/p6/x.go")"; deny "CRLF go.mod refuses"
  mkdir -p "$T/nomod"
  fresh; run "$(js s "$T/nomod/x.go")"; silent "no go.mod above is silent"
  fresh; run "$(js s "$T/p1/README.md")"; silent ".md file is silent"
  fresh; run "$(js s "$T/p1/web/x.go")"; silent "web/ below go.mod is silent"
  proj "$T/web/docs/proj"
  fresh; run "$(js s "$T/web/docs/proj/internal/x.go")"; deny "project under web/docs/ still refuses"
  fresh; run "$(js s "$T/p1/new/deep/x.go")"; deny "folder that does not exist yet refuses"
  fresh; run "$(js s internal/x.go "$T/p1")"; deny "relative file_path with cwd refuses"
  proj "$T/my proj"
  fresh; run "$(js s "$T/my proj/my file.go")"; deny "spaces in folder and file name refuse"
  fresh; run ""; silent "empty stdin is silent"
  fresh; run "not json"; silent "not json is silent"

  fresh; mkdir "$T/bin"
  local t; for t in cat id mkdir awk; do ln -s "$(command -v "$t")" "$T/bin/$t"; done
  run "$(js s "$T/p1/x.go")" PATH="$T/bin"; silent "PATH without jq is silent"
  rm -rf "${T:?}/bin"

  fresh; M=/proc/nope/m; run "$(js s "$T/p1/x.go")"; silent "marker folder that cannot be created is silent"
  fresh; mkdir -m 500 "$M"; run "$(js s "$T/p1/x.go")"; chmod 700 "$M"
  if [ -z "$(ls "$M")" ]; then silent "marker folder not writable is silent, no file"; else bad "marker folder not writable is silent, no file"; fi
  fresh; run "$(js s "$T/p1/x.go")" CLAUDE_PLUGIN_ROOT=/x; deny "CLAUDE_PLUGIN_ROOT set names mmw:hexago-ddd" '`mmw:hexago-ddd`'
  fresh; ARGS=(--also extra-skill); run "$(js s "$T/p1/x.go")"; deny "--also names both" '`hexago-ddd` and `extra-skill`'
  fresh; run "$(js '../../x y' "$T/p1/x.go")"
  if [ "$(ls "$M")" = hexago-ddd-xy ]; then deny "session id ../../x y refuses, one file hexago-ddd-xy"; else bad "session id ../../x y refuses, one file hexago-ddd-xy"; fi
  fresh; run "$(js /// "$T/p1/x.go")"
  if [ ! -e "$M" ] || [ -z "$(ls "$M")" ]; then silent "session id /// is silent, no file"; else bad "session id /// is silent, no file"; fi
  mkdir -p "$T/sib2"; proj "$T/proj"
  fresh; run "$(js s ../proj/internal/x.go "$T/sib2")"; deny "../ relative path from a sibling folder refuses"
  fresh; mkdir "$T/realdir"; ln -s "$T/realdir" "$T/link"; M=$T/link; run "$(js s "$T/p1/x.go")"; silent "marker folder that is a symlink is silent"
  fresh; M=$T/link/; run "$(js s "$T/p1/x.go")"; silent "marker folder given as symlink/ is silent"
  fresh; ARGS=(--also 'a"b'); run "$(js s "$T/p1/x.go")"; deny "--also a\"b still parses" 'a\"b'

  # subagents share the session id but carry an agent_id: one reminder per agent
  jsa() { jq -nc --arg s "$1" --arg f "$2" --arg a "$3" '{session_id:$s,cwd:"",agent_id:$a,tool_input:{file_path:$f}}'; }
  fresh; run "$(jsa s "$T/p1/x.go" a1)"; deny "agent a1 refuses"
  run "$(jsa s "$T/p1/x.go" a2)"; deny "other agent a2, same session, refuses too"
  fresh; run "$(jsa s "$T/p1/x.go" a1)"; deny "agent a1 first call refuses"
  run "$(jsa s "$T/p1/x.go" a1)"; silent "agent a1 second call is silent"
  fresh; run "$(js s "$T/p1/x.go")"; deny "main session refuses"
  run "$(jsa s "$T/p1/x.go" a1)"; deny "subagent of the same session refuses too"
  run "$(js s "$T/p1/x.go")"; silent "main session again is silent"
  fresh; run "$(js s "$T/p1/x.go")"; deny "main session refuses before empty-looking agent_id"
  run "$(jsa s "$T/p1/x.go" ../..)"; silent "agent_id ../.. counts as main, silent"
  if [ "$(ls "$M")" = hexago-ddd-s ] && [ ! -e "$T"/hexago-ddd-s ]; then ok "agent_id ../.. creates no other file"; else bad "agent_id ../.. creates no other file"; fi

  # the plugin's copy yields to a copy the project registers itself
  mkdir -p "$T/own/.claude/hooks" "$T/bare"; : >"$T/own/.claude/hooks/hexago-ddd-remind.sh"
  fresh; run "$(js s "$T/p1/x.go")" CLAUDE_PLUGIN_ROOT=/x CLAUDE_PROJECT_DIR="$T/own"
  if { [ ! -e "$M" ] || [ -z "$(ls "$M")" ]; }; then silent "plugin copy yields to the project copy, no marker"; else bad "plugin copy yields to the project copy, no marker"; fi
  ARGS=(--also extra-skill); run "$(js s "$T/p1/x.go")" CLAUDE_PROJECT_DIR="$T/own"; deny "project copy still speaks after the plugin copy yielded" '`hexago-ddd` and `extra-skill`'
  fresh; run "$(js s "$T/p1/x.go")" CLAUDE_PLUGIN_ROOT=/x CLAUDE_PROJECT_DIR="$T/bare"; deny "plugin copy speaks when the project has no copy" '`mmw:hexago-ddd`'
  fresh; run "$(js s "$T/p1/x.go" "$T/own")" CLAUDE_PLUGIN_ROOT=/x; silent "plugin copy yields, project found from input cwd"
  fresh; run "$(js s "$T/p1/x.go")" CLAUDE_PROJECT_DIR="$T/own"; deny "project copy never yields to itself" '`hexago-ddd`'

  [ "$fails" = 0 ]
}

if [ "$selftest" = 1 ]; then
  self_test
  exit $?
fi
main
