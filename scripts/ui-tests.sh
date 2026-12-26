#!/bin/sh
# Run fjord's UI tests (test/ui) against a live fjordd, through the real
# pages, and check they left nothing behind.
#
#   scripts/ui-tests.sh <host> [test...]
#
#   host   ssh destination running fjordd (root@192.168.4.103), or `local`
#          for this machine (podman through doas; `local@<ip>` names the
#          address other machines reach it at, else the first LAN address)
#   test   names from test/ui (open-link, wording, ...); default: the whole
#          suite in order, without the opt-in ones (see OPT_IN below)
#
# A test is test/ui/<name>.js, run in ghcr.io/daemonless/playwright ON THE
# HOST with --network host, so 127.0.0.1:3567 is fjordd. An optional
# test/ui/<name>.sh beside it, sourced here, adds what a browser cannot do:
#   before()   set the host up (an image to remove so a pull is real, a
#              network made by hand); return 1 to skip the test
#   after()    check from off-host and clean up (a published port must be
#              reached from another machine: pf never redirects a host to
#              itself), print PASS/FAIL lines like the script does
#   main()     run the script itself, for a test that runs it more than once;
#              its own PASS/FAIL lines go through say, so they are counted
#   UI_ENV     extra -e settings for the container
# A test that only means something on some hosts says so in its .js, in a
# line of its own: `// needs: freebsd appjail` (freebsd, linux, appjail;
# lanlab: the lab bridges test/ui/README.md lists).
# Elsewhere it is skipped, not failed.
# Helpers for them: on, answers, del_stack, del_net, run_js, say (below).
#
# Screenshots land in test/ui/out/<name>/. Exits 1 if any line failed or
# anything named t-* is left on the host afterwards.
#
# The suite drives the host's real podman, appjail and fjordd: point it at a
# disposable VM, never at a host whose stacks matter. test/ui/README.md says
# what the host needs (bridges, networks, free space).
set -u

usage() { sed -n '4,9p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }
[ $# -ge 1 ] || usage
HOST=$1
shift
cd "$(dirname "$0")/.."

LOCAL=0
case "$HOST" in local|local@*) LOCAL=1 ;; esac
if [ "$LOCAL" = 1 ]; then
  IP=${HOST#local}; IP=${IP#@}
  [ -n "$IP" ] || IP=$(ifconfig 2>/dev/null | awk '/inet /&&!/127\./{print $2; exit}')
  SUDO=$(command -v doas || command -v sudo)
  # fjordd listens on localhost here; $IP is only for the off-host checks.
  FJORD="http://127.0.0.1:3567"
else
  IP=${HOST#*@}
  FJORD="http://$IP:3567"
fi
REMOTE=/root/fjord-ui-tests

# Sign in once for the whole run, as FJORD_USER (default admin) with
# FJORD_PASSWORD; the tests' browsers and the curl helpers carry the session
# (test/ui/session.js), and it is signed out at the end. Nothing when
# fjord's sign-in is off.
# signs_in: whether this fjordd asks for a sign-in (no: off, or a fjordd
# from before sign-in, which has no /api/auth/state).
signs_in() {
  _st=$(curl -s --max-time 10 -w '\n%{http_code}' "$FJORD/api/auth/state") || return 1
  case $_st in *'"off":true'*|*404) return 1 ;; esac
}
signin() {
  signs_in || return 0
  [ -n "${FJORD_PASSWORD:-}" ] || { echo "fjord asks for a sign-in: set FJORD_PASSWORD (and FJORD_USER when not admin)" >&2; return 1; }
  _pw=$(printf '%s' "$FJORD_PASSWORD" | sed 's/[\\"]/\\&/g')
  curl -s --max-time 30 -c - -o /dev/null -H "Origin: $FJORD" -H 'Content-Type: application/json' \
    -d "{\"user\":\"${FJORD_USER:-admin}\",\"password\":\"$_pw\"}" "$FJORD/api/auth/login" |
    awk '$6 == "fjord_session" { print $7 }'
}
FJORD_SESSION=$(signin) || exit 1
if signs_in && [ -z "$FJORD_SESSION" ]; then
  echo "signing in to $FJORD failed: check FJORD_USER / FJORD_PASSWORD" >&2
  exit 1
fi
FJORD_COOKIE="fjord_session=$FJORD_SESSION"
trap 'curl -s -o /dev/null --max-time 10 -X POST -H "Origin: $FJORD" -b "$FJORD_COOKIE" "$FJORD/api/auth/logout"' EXIT
IMAGE=ghcr.io/daemonless/playwright:latest
OUT=test/ui/out

# The default order: cheap and read-only first, the long installs last.
# One test per line: a PR that adds a test changes one line of its own
# instead of this whole list, so two such PRs merge without a conflict.
SUITE="
open-link
switch-stack
keys
default-install
banner
update
wording
busy
output-elsewhere
shell-light
folders
host-caps
outcome
history
layout
tag-picker
arch
retag-var
leftover
french
netavark
appjail-dns
dns-port
appjail-update
update-stopped
update-badtag
autoupdate
row-failed
restart-row
privdel
apply
wire
type
matrix
multi
net-event
extra
restart
store-off
names-linked
names-again
shortcuts
system-tabs
keep-tab
jobs-banner
failure-notices
excerpt
busy-clear
migrate-dataset
restore-points
kept-reinstall
network-edit
linux
persistent-jails
"
# Opt-in: image-specific, or needing something the default host lacks.
OPT_IN="lnms-admin choice netavark-switch"

step() { printf '\n==> %s\n' "$*"; }
# on runs a command on the host (as root either way).
on() { if [ "$LOCAL" = 1 ]; then $SUDO sh -c "$*"; else ssh -o BatchMode=yes "$HOST" "$@"; fi; }
# get <remote glob> <local dir> copies files back from the host.
get() { if [ "$LOCAL" = 1 ]; then $SUDO sh -c "cp $1 '$2' && chown -R $(id -u) '$2'"; else scp -q "$HOST:$1" "$2"; fi; }
# answers <url> [tries] succeeds when the url answers 200 from off-host: from
# HERE, or from OFFHOST (an ssh destination) when the host is this machine,
# since pf never redirects a host's published port to itself.
answers() {
  _tries=${2:-12}
  while [ "$_tries" -gt 0 ]; do
    if [ -n "${OFFHOST:-}" ]; then _code=$(ssh -o BatchMode=yes "$OFFHOST" curl -s -o /dev/null -w "'%{http_code}'" --max-time 5 "$1")
    else _code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$1"); fi
    [ "$_code" = 200 ] && return 0
    _tries=$((_tries - 1)); sleep 5
  done
  return 1
}
# del_stack <name>... deletes stacks with their data through fjordd.
del_stack() { for _s in "$@"; do curl -s -o /dev/null --max-time 180 -b "$FJORD_COOKIE" -X DELETE -H "Origin: $FJORD" "$FJORD/api/stacks/$_s?data=1"; done; }
# say prints a line and keeps it in the test's log, where PASS/FAIL are
# counted (after()'s output is already kept; main() has to use this).
say() { echo "$*" | tee -a "$LOG"; }
# del_net <name> <engine> deletes a network through fjordd.
del_net() { curl -s -o /dev/null --max-time 60 -b "$FJORD_COOKIE" -X DELETE -H "Origin: $FJORD" "$FJORD/api/networks/$1?engine=$2"; }
# run_js <name> [-e K=V ...] runs the script on the host; output goes to the
# terminal and the test's log.
run_js() {
  _js=$1; shift
  _tmp="$OUT/.run_js.$$"
  on "cd $REMOTE && podman run --rm --network host $* $JS_MOUNTS -e FJORD_SESSION=$FJORD_SESSION -e HOST_OS=$HOST_OS -e HOST_ADDR=$IP \
    -v \$PWD/$_js.js:/app/t.js:ro$Z -v \$PWD/session.js:/app/session.js:ro$Z -v \$PWD/out:/out${Z:+:z} \
    $IMAGE node /app/t.js" >"$_tmp" 2>&1
  _rc=$?
  grep -v -E '^\[(usermod|init)\]' "$_tmp" | tee -a "$LOG"
  rm -f "$_tmp"
  return "$_rc"
}

tests=$*
[ -n "$tests" ] || tests=$SUITE
for t in $tests; do [ -f "test/ui/$t.js" ] || { echo "no test/ui/$t.js" >&2; exit 2; }; done

step "Copying test/ui to $HOST:$REMOTE"
on "mkdir -p $REMOTE/out && chmod 1777 $REMOTE/out" || exit 1   # the container writes screenshots as its PUID
# The daemonless image is a FreeBSD one. A Linux host runs Microsoft's, at the
# same playwright version, with playwright-core installed once beside the tests.
# Its mounts need :z, or SELinux keeps the container out of them; FreeBSD's
# podman takes no such option.
JS_MOUNTS= Z=
if [ "$(on uname -s)" = Linux ]; then
  PW=1.64.1 Z=,z
  IMAGE=mcr.microsoft.com/playwright:v$PW-noble
  on "mkdir -p $REMOTE/node; [ -d $REMOTE/node/node_modules/playwright-core ] || podman run --rm -v $REMOTE/node:/n:z -w /n $IMAGE npm install --prefix /n playwright-core@$PW" >/dev/null || exit 1
  on "[ -d $REMOTE/node/node_modules/playwright-core ]" || { echo "playwright-core did not install on $HOST" >&2; exit 1; }
  JS_MOUNTS="-v $REMOTE/node/node_modules:/node_modules:ro,z -e NODE_PATH=/node_modules"
fi
if [ "$LOCAL" = 1 ]; then $SUDO cp test/ui/*.js "$REMOTE/" || exit 1; else scp -q test/ui/*.js "$HOST:$REMOTE/" || exit 1; fi
[ "$LOCAL" = 1 ] && [ -z "${OFFHOST:-}" ] && echo "note: OFFHOST is not set, so off-host checks run from this machine" >&2
on "podman image exists $IMAGE" || { echo "$IMAGE is not on $HOST: podman pull it first" >&2; exit 1; }
rm -rf "$OUT"; mkdir -p "$OUT"

HOST_OS=$(on uname -s | tr '[:upper:]' '[:lower:]')
HOST_APPJAIL=$(on 'command -v appjail >/dev/null && echo yes')
HOST_LANLAB=$(on 'for b in lanbridge lanbridge2 v6lab; do ifconfig $b >/dev/null 2>&1 || ip link show $b >/dev/null 2>&1 || exit 0; done; echo yes')
# lacks <test> names what the test's `// needs:` line asks for that this host
# does not have, or nothing.
lacks() {
  for _n in $(sed -n 's|^// needs: *||p' "test/ui/$1.js" | head -n 1); do
    case $_n in
      freebsd|linux) [ "$HOST_OS" = "$_n" ] || printf '%s ' "$_n" ;;
      appjail) [ -n "$HOST_APPJAIL" ] || printf '%s ' "$_n" ;;
      lanlab) [ -n "$HOST_LANLAB" ] || printf '%s ' "$_n" ;;
      *) printf '%s(unknown) ' "$_n" ;;
    esac
  done
}

pass=0; fail=0; skipped=""; failed=""
for t in $tests; do
  step "$t"
  LOG="$OUT/$t.log"; : > "$LOG"
  _lack=$(lacks "$t")
  if [ -n "$_lack" ]; then echo "SKIP $t: needs ${_lack% }"; skipped="$skipped $t"; continue; fi
  unset -f before after main 2>/dev/null; UI_ENV=""
  [ -f "test/ui/$t.sh" ] && . "test/ui/$t.sh"
  on "rm -f $REMOTE/out/*.png"
  if command -v before >/dev/null 2>&1 && ! before; then
    echo "SKIP $t"; skipped="$skipped $t"; continue
  fi
  if command -v main >/dev/null 2>&1; then main; _rc=$?; else run_js "$t" $UI_ENV; _rc=$?; fi
  if [ "$_rc" -ne 0 ]; then say "FAIL $t: exited with status $_rc"; fi
  if command -v after >/dev/null 2>&1; then after | tee -a "$LOG"; fi
  mkdir -p "$OUT/$t" && get "$REMOTE/out/*.png" "$OUT/$t/" 2>/dev/null
  p=$(grep -c '^PASS' "$LOG"); f=$(grep -c '^FAIL' "$LOG"); s=$(grep -c '^SKIP' "$LOG")
  if [ "$p" -eq 0 ] && [ "$f" -eq 0 ] && [ "$s" -gt 0 ]; then
    skipped="$skipped $t"
    printf '%s: skipped\n' "$t"
    continue
  fi
  if [ "$p" -eq 0 ] && [ "$f" -eq 0 ] && [ "$s" -eq 0 ]; then
    say "FAIL $t: produced no PASS, FAIL or SKIP lines"
    f=1
  fi
  pass=$((pass + p)); fail=$((fail + f))
  [ "$f" -gt 0 ] && failed="$failed $t"
  printf '%s: %s passed, %s failed\n' "$t" "$p" "$f"
done

step "Leftovers on $HOST"
left=$(on 'c=$(podman ps -a --format "{{.Names}}" | grep "^t-"); n=$(podman network ls --format "{{.Name}}" | grep "^t-"); j=$(appjail jail list -HIpt name 2>/dev/null | grep "^t[-_]"); echo "$c $n $j" | tr -s " \n" " "' | sed 's/^ *//;s/ *$//')
if [ -n "$left" ]; then echo "FAIL leftovers: $left"; fail=$((fail + 1)); else echo "PASS nothing named t-* (or a jail t_*) left behind"; fi

step "Summary"
printf '%s passed, %s failed' "$pass" "$fail"
[ -n "$failed" ] && printf ' (in:%s)' "$failed"
[ -n "$skipped" ] && printf '; skipped:%s' "$skipped"
printf '\nScreenshots and logs: %s/\n' "$OUT"
[ "$fail" -eq 0 ]
