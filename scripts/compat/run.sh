#!/usr/bin/env bash
# The compatibility matrix, the same locally and in CI: this tree against each
# tag in COMPAT_VERSIONS in both roles (codes, contact, link, local), the
# COMPAT_OLD tag refused by name, and the compression rows. Every tree daemon
# runs with its default config (compression on) unless a row turns it off.
#
# Usage: scripts/compat/run.sh [--keep]. Variables: COMPAT_WORK,
# COMPAT_VERSIONS ("v0.5.0 v0.5.1"), COMPAT_OLD (v0.4.8, "" skips it),
# COMPAT_TIMEOUT (120 s), COMPAT_LANE_WAIT (20 s, how long a tree daemon facing
# a 0.5.x build may take to log that it stays on TCP), COMPAT_EXPECT_MODE (the
# mode of the internet rows; unset accepts any, and a local row expects lan).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
KEEP=0
for a in "$@"; do
  case "$a" in
    --keep) KEEP=1 ;;
    -h|--help) sed -n '2,30p' "$0"; exit 0 ;;
    *) echo "unknown argument: $a" >&2; exit 2 ;;
  esac
done

VERSIONS="${COMPAT_VERSIONS-v0.5.0 v0.5.1}"
OLD="${COMPAT_OLD-v0.4.8}"
TIMEOUT="${COMPAT_TIMEOUT:-120}"
LANE_WAIT="${COMPAT_LANE_WAIT:-20}"
EXPECT_MODE="${COMPAT_EXPECT_MODE:-}"
WORK="${COMPAT_WORK:-$(mktemp -d "${TMPDIR:-/tmp}/kd-compat.XXXXXX")}"
BIN="$WORK/bin"
LOGS="$WORK/logs"
PEERS="$WORK/peers"
mkdir -p "$BIN" "$LOGS" "$PEERS"
# Unix socket paths are capped at about 100 bytes, so the daemons' sockets live
# in a short directory of their own, not under the work directory.
SOCKDIR="$(mktemp -d /tmp/kdc.XXXXXX)"

RESULTS="$WORK/results.txt"
: >"$RESULTS"
FAILED=0
RELAY_PID=""

say() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*"; }

cleanup() {
  local code=$?
  for d in "$PEERS"/*/; do
    [ -f "$d/pid" ] || continue
    kill "$(cat "$d/pid")" 2>/dev/null || true
  done
  [ -n "$RELAY_PID" ] && kill "$RELAY_PID" 2>/dev/null || true
  rm -rf "$SOCKDIR"
  if [ "$KEEP" = 1 ] || [ "$code" != 0 ] || [ "$FAILED" != 0 ]; then
    say "work directory kept: $WORK"
  else
    rm -rf "$WORK"
  fi
}
trap cleanup EXIT

# ---- JSON helpers (python3, present on every runner) ------------------------

# jget <path> reads JSON on stdin and prints the value at a dotted path, or an
# empty line when the path is missing.
jget() {
  python3 -I -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    print(""); sys.exit(0)
for k in sys.argv[1].split("."):
    if isinstance(d, dict) and k in d:
        d = d[k]
    else:
        print(""); sys.exit(0)
if d is None:
    print("")
else:
    print(d if not isinstance(d, (list, dict)) else json.dumps(d))' "$1"
}

# ---- builds -----------------------------------------------------------------

build_tree() {
  say "building kd from the working tree"
  (cd "$ROOT" && go build -o "$BIN/kd-tree" ./cmd/kd)
  say "building compatrelay"
  (cd "$ROOT" && go build -o "$BIN/compatrelay" ./tests/cmd/compatrelay)
}

build_tag() {
  local tag=$1 src="$WORK/src/$1"
  if [ -x "$BIN/kd-$tag" ]; then return; fi
  say "building kd from $tag"
  mkdir -p "$src"
  git -C "$ROOT" archive --format=tar "$tag" | tar -x -C "$src"
  # The tag's own go.mod picks its toolchain; GOTOOLCHAIN=auto fetches it.
  (cd "$src" && GOTOOLCHAIN=auto go build -o "$BIN/kd-$tag" ./cmd/kd) \
    >"$LOGS/build-$tag.log" 2>&1 || { cat "$LOGS/build-$tag.log"; return 1; }
}

# ---- relay and bridge ---------------------------------------------------------

start_relay() {
  "$BIN/compatrelay" >"$LOGS/compatrelay.out" 2>"$LOGS/compatrelay.log" &
  RELAY_PID=$!
  local i=0
  while [ $i -lt 50 ]; do
    if grep -q '^BRIDGE_ADDR=' "$LOGS/compatrelay.out" 2>/dev/null; then break; fi
    sleep 0.1; i=$((i + 1))
  done
  RELAY_URL="$(sed -n 's/^RELAY_URL=//p' "$LOGS/compatrelay.out")"
  BRIDGE_ADDR="$(sed -n 's/^BRIDGE_ADDR=//p' "$LOGS/compatrelay.out")"
  [ -n "$RELAY_URL" ] && [ -n "$BRIDGE_ADDR" ] || { echo "compatrelay did not start"; cat "$LOGS/compatrelay.log"; exit 1; }
  say "relay $RELAY_URL bridge $BRIDGE_ADDR"
}

# ---- daemons ------------------------------------------------------------------

# start_daemon <name> <binary> <inbound-port> <outbound-port> [VAR=value ...]
# A CONFIG_TOML=<text> argument becomes the daemon's config.toml. The caller's
# compression variables never reach a daemon, so a row sees the default.
start_daemon() {
  local name=$1 bin=$2 in=$3 out=$4; shift 4
  local dir="$PEERS/$name" a envs=()
  rm -rf "$dir"; mkdir -p "$dir/cfg" "$dir/save" "$dir/mount"
  echo "$bin" >"$dir/bin"
  for a in "$@"; do
    case "$a" in
      CONFIG_TOML=*) printf '%s\n' "${a#CONFIG_TOML=}" >"$dir/cfg/config.toml" ;;
      *) envs+=("$a") ;;
    esac
  done
  env -u KD_COMPRESSION -u KEIBIDROP_COMPRESSION ${envs[@]+"${envs[@]}"} \
    KEIBIDROP_CONFIG_DIR="$dir/cfg" KD_SOCKET="$SOCKDIR/$name.sock" KD_NO_FUSE=1 \
    KD_SAVE_PATH="$dir/save" KD_MOUNT_PATH="$dir/mount" KD_LOG_FILE="$LOGS/$name.log" \
    KD_RELAY="$RELAY_URL" KD_BRIDGE="$BRIDGE_ADDR" \
    KD_INBOUND_PORT="$in" KD_OUTBOUND_PORT="$out" \
    "$bin" start >"$LOGS/$name.stdout" 2>&1 &
  echo $! >"$dir/pid"
  local i=0
  while [ $i -lt 100 ]; do
    if [ "$(kdc "$name" show fingerprint 2>/dev/null | jget ok)" = "True" ]; then return 0; fi
    sleep 0.2; i=$((i + 1))
  done
  echo "daemon $name did not come up"; cat "$LOGS/$name.stdout"; return 1
}

# kdc <name> <verb...> runs a kd verb against the named daemon.
kdc() {
  local name=$1; shift
  KD_SOCKET="$SOCKDIR/$name.sock" "$(cat "$PEERS/$name/bin")" "$@" 2>&1
}

stop_daemon() {
  local name=$1 dir="$PEERS/$1"
  [ -f "$dir/pid" ] || return 0
  kdc "$name" stop >/dev/null 2>&1 || true
  local pid; pid="$(cat "$dir/pid")"
  local i=0
  while kill -0 "$pid" 2>/dev/null && [ $i -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
  kill "$pid" 2>/dev/null || true
  rm -f "$dir/pid"
}

fingerprint() { kdc "$1" show fingerprint | jget data.fingerprint; }

# ---- checks -------------------------------------------------------------------

record() { # <row> <PASS|FAIL> <detail>
  printf '%-34s %-4s %s\n' "$1" "$2" "$3" | tee -a "$RESULTS"
  [ "$2" = PASS ] || FAILED=1
}

# connect <creator> <joiner> runs create on one and join on the other and
# prints the two JSON responses, creator first, separated by a newline.
connect() {
  local creator=$1 joiner=$2
  kdc "$creator" create "--timeout=$TIMEOUT" >"$PEERS/$creator/create.json" &
  local cpid=$!
  sleep 1
  kdc "$joiner" join "--timeout=$TIMEOUT" >"$PEERS/$joiner/join.json" || true
  wait "$cpid" || true
  cat "$PEERS/$creator/create.json"; echo; cat "$PEERS/$joiner/join.json"; echo
}

# answer_pairing <name> <peer-code> answers yes on a 0.6.0 daemon to the
# pairing request from peer-code: in Local mode both people accept a stranger.
# It tries until the request shows or the connect's time is up.
answer_pairing() {
  local name=$1 fp=$2 i=0
  while [ $i -lt $((TIMEOUT * 5)) ]; do
    [ "$(kdc "$name" accept "$fp" | jget ok)" = "True" ] && return 0
    sleep 0.2; i=$((i + 1))
  done
  return 1
}

# connect_answering <creator> <joiner> <creator-is-tree> <joiner-is-tree> is
# connect while each 0.6.0 side answers the other side's pairing request.
connect_answering() {
  local A=$1 B=$2 ctree=$3 jtree=$4 afp bfp pids="" p
  afp="$(fingerprint "$A")"; bfp="$(fingerprint "$B")"
  if [ "$ctree" = 1 ]; then answer_pairing "$A" "$bfp" >/dev/null & pids="$pids $!"; fi
  if [ "$jtree" = 1 ]; then answer_pairing "$B" "$afp" >/dev/null & pids="$pids $!"; fi
  connect "$A" "$B"
  for p in $pids; do kill "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; done
}

# check_session <row> <name> <peer-is-tree 0|1> <expect-quic-up 0|1> [<note>]
# Checks a connected daemon's peer-info: the mode, the QUIC lane, and on a 0.6.0
# daemon the peer's version, caps and name. The note follows the lane's state.
check_session() {
  local row=$1 name=$2 peer_tree=$3 want_quic=$4 note=${5:-}
  local info mode quic ver caps pname want_name=""
  info="$(kdc "$name" peer-info)"
  mode="$(echo "$info" | jget data.connection_mode)"
  quic="$(echo "$info" | jget data.quic_lane)"
  ver="$(echo "$info" | jget data.peer_version)"
  caps="$(echo "$info" | jget data.peer_caps)"
  pname="$(echo "$info" | jget data.peer_name)"
  if [ "$peer_tree" = 1 ]; then
    case "$name" in *-creator) want_name="Compat Joiner" ;; *) want_name="Compat Creator" ;; esac
  fi
  case "$mode" in
    direct|bridge|direct-out|lan) ;;
    *) record "$row" FAIL "$name: connection_mode=$mode"; return ;;
  esac
  # COMPAT_EXPECT_MODE names the mode of the internet rows (codes, contact,
  # link). A local row runs in lan mode, whatever the lane does.
  local want_mode="$EXPECT_MODE"
  case "$row" in *" local") want_mode=lan ;; esac
  if [ -n "$want_mode" ] && [ "$mode" != "$want_mode" ]; then
    record "$row" FAIL "$name: connection_mode=$mode, expected $want_mode"; return
  fi
  if [ "$want_quic" = 1 ] && [ "$quic" != "up" ]; then
    record "$row" FAIL "$name: quic_lane=$quic${note:+ $note}, expected up"; return
  fi
  if [ -n "$ver" ]; then
    local want=1; [ "$peer_tree" = 1 ] && want=2
    if [ "$ver" != "$want" ]; then
      record "$row" FAIL "$name: peer_version=$ver, expected $want"; return
    fi
    if [ "$peer_tree" = 1 ] && ! echo "$caps" | grep -q '"names"'; then
      record "$row" FAIL "$name: peer_caps=$caps lacks names"; return
    fi
    if [ "$peer_tree" = 0 ] && [ "$caps" != "null" ] && [ -n "$caps" ] && [ "$caps" != "[]" ]; then
      record "$row" FAIL "$name: a 0.5.x peer advertised caps $caps"; return
    fi
    if [ "$pname" != "$want_name" ]; then
      record "$row" FAIL "$name: peer_name=\"$pname\", expected \"$want_name\""; return
    fi
  fi
  record "$row" PASS "$name: mode=$mode quic=$quic${note:+ $note} peer_version=${ver:-n/a} caps=${caps:-n/a} peer_name=${pname:-n/a}"
}

# now_ms prints the wall clock in milliseconds (the date of macOS has no %N).
now_ms() { python3 -I -c 'import time; print(int(time.time() * 1000))'; }

# check_tcp_only <row> <name> checks a tree daemon whose friend runs 0.5.x: the
# pair stays on TCP by design. 0.6.0 opens the QUIC lane only with a build that
# salts each lane conn, and 0.5.x does not, so the tree side keeps the lane down
# and logs why. The row waits at most LANE_WAIT s for that line, then checks the
# lane is not up.
check_tcp_only() {
  local row=$1 name=$2 t0
  t0="$(now_ms)"
  until grep -q 'does not salt lane conns' "$LOGS/$name.log" 2>/dev/null; do
    if [ $(( $(now_ms) - t0 )) -ge $((LANE_WAIT * 1000)) ]; then
      record "$row" FAIL "$name: no 'does not salt lane conns' line after $LANE_WAIT s"; return
    fi
    sleep 0.25
  done
  if [ "$(kdc "$name" peer-info | jget data.quic_lane)" = up ]; then
    record "$row" FAIL "$name: quic_lane=up with a 0.5.x friend, expected TCP only"; return
  fi
  record "$row" PASS "$name: TCP only, the 0.5.x friend does not salt lane conns"
}

# name_daemons <creator> <joiner> <creator-is-tree> <joiner-is-tree> gives each
# tree daemon the display name check_session expects. A 0.5.x build has no
# set-name verb and sends no name.
name_daemons() {
  local A=$1 B=$2 ctree=$3 jtree=$4
  [ "$ctree" = 1 ] && kdc "$A" set-name "Compat Creator" >/dev/null
  [ "$jtree" = 1 ] && kdc "$B" set-name "Compat Joiner" >/dev/null
  return 0
}

# ---- the rows -----------------------------------------------------------------

# pair_internet <label> <creator-bin> <joiner-bin> <creator-is-tree> <joiner-is-tree>
pair_internet() {
  local label=$1 cbin=$2 jbin=$3 ctree=$4 jtree=$5
  local A="$label-creator" B="$label-joiner"
  start_daemon "$A" "$cbin" 26101 26102
  start_daemon "$B" "$jbin" 26201 26202
  name_daemons "$A" "$B" "$ctree" "$jtree"
  local afp bfp out
  afp="$(fingerprint "$A")"; bfp="$(fingerprint "$B")"

  # codes
  kdc "$A" register "$bfp" >/dev/null
  kdc "$B" register "$afp" >/dev/null
  out="$(connect "$A" "$B")"
  if [ "$(echo "$out" | head -1 | jget ok)" = "True" ] && [ "$(echo "$out" | tail -1 | jget ok)" = "True" ]; then
    check_session "$label codes" "$A" "$jtree" 0
    check_session "$label codes" "$B" "$ctree" 0
  else
    record "$label codes" FAIL "$(echo "$out" | tr '\n' ' ')"
    stop_daemon "$A"; stop_daemon "$B"; return
  fi

  # contact: save each other, drop the session, reconnect by contact
  kdc "$A" save-contact joiner >/dev/null
  kdc "$B" save-contact creator >/dev/null
  kdc "$A" disconnect >/dev/null; kdc "$B" disconnect >/dev/null
  sleep 2
  kdc "$A" quick-connect "$bfp" >/dev/null
  kdc "$B" quick-connect "$afp" >/dev/null
  local wa wb
  wa="$(kdc "$A" wait-connected "--timeout=$TIMEOUT")"
  wb="$(kdc "$B" wait-connected "--timeout=$TIMEOUT")"
  if [ "$(echo "$wa" | jget ok)" = "True" ] && [ "$(echo "$wb" | jget ok)" = "True" ]; then
    check_session "$label contact" "$A" "$jtree" 0
    check_session "$label contact" "$B" "$ctree" 0
  else
    record "$label contact" FAIL "$(echo "$wa $wb" | tr '\n' ' ')"
  fi
  kdc "$A" disconnect >/dev/null; kdc "$B" disconnect >/dev/null
  sleep 2

  # link: the joiner registers the creator's invite link, not the bare code
  local link
  link="$(kdc "$A" invite | jget data.invite_link)"
  if [ -z "$link" ]; then
    record "$label link" FAIL "$A gave no invite link"
  else
    kdc "$A" register "$bfp" >/dev/null
    kdc "$B" register "$link" >/dev/null
    out="$(connect "$A" "$B")"
    if [ "$(echo "$out" | head -1 | jget ok)" = "True" ] && [ "$(echo "$out" | tail -1 | jget ok)" = "True" ]; then
      check_session "$label link" "$A" "$jtree" 0
      check_session "$label link" "$B" "$ctree" 0
    else
      record "$label link" FAIL "$(echo "$out" | tr '\n' ' ')"
    fi
  fi
  stop_daemon "$A"; stop_daemon "$B"
}

# pair_local <label> <creator-bin> <joiner-bin> <creator-is-tree> <joiner-is-tree>
# Local mode: no relay, a direct loopback dial, the QUIC lane over loopback UDP.
pair_local() {
  local label=$1 cbin=$2 jbin=$3 ctree=$4 jtree=$5
  local A="$label-creator" B="$label-joiner"
  start_daemon "$A" "$cbin" 26301 26302 KD_LOCAL=1
  start_daemon "$B" "$jbin" 26401 26402 KD_LOCAL=1
  name_daemons "$A" "$B" "$ctree" "$jtree"
  kdc "$A" register "[::1]:26401" >/dev/null
  kdc "$B" register "[::1]:26301" >/dev/null
  local out
  out="$(connect_answering "$A" "$B" "$ctree" "$jtree")"
  if [ "$(echo "$out" | head -1 | jget ok)" = "True" ] && [ "$(echo "$out" | tail -1 | jget ok)" = "True" ]; then
    if [ "$ctree" = 0 ] || [ "$jtree" = 0 ]; then
      # With a 0.5.x build on one side the session runs on TCP alone: 0.6.0
      # keeps the QUIC lane for builds that salt each lane conn (check_tcp_only).
      check_session "$label local" "$A" "$jtree" 0
      check_session "$label local" "$B" "$ctree" 0
      if [ "$ctree" = 1 ]; then check_tcp_only "$label local" "$A"; fi
      if [ "$jtree" = 1 ]; then check_tcp_only "$label local" "$B"; fi
    else
      # Both builds have the fix for that race, so a single read 3 s after the
      # connect must see the lane up: this row guards the fix.
      sleep 3 # the lane comes up beside the session
      check_session "$label local" "$A" "$jtree" 1
      check_session "$label local" "$B" "$ctree" 1
    fi
  else
    record "$label local" FAIL "$(echo "$out" | tr '\n' ' ')"
  fi
  stop_daemon "$A"; stop_daemon "$B"
}

# pair_refused <label> <creator-bin> <joiner-bin> <tree-side creator|joiner> The
# tree must refuse the old build with the named error.
pair_refused() {
  local label=$1 cbin=$2 jbin=$3 side=$4
  local A="$label-creator" B="$label-joiner"
  start_daemon "$A" "$cbin" 26501 26502
  start_daemon "$B" "$jbin" 26601 26602
  local afp bfp out
  afp="$(fingerprint "$A")"; bfp="$(fingerprint "$B")"
  kdc "$A" register "$bfp" >/dev/null
  kdc "$B" register "$afp" >/dev/null
  out="$(COMPAT_TIMEOUT=$TIMEOUT connect "$A" "$B")"
  local mine
  if [ "$side" = creator ]; then mine="$(echo "$out" | head -1)"; else mine="$(echo "$out" | tail -1)"; fi
  if [ "$(echo "$mine" | jget ok)" = "False" ] && echo "$mine" | grep -q 'older than 0.5.0'; then
    record "$label refused" PASS "$side: $(echo "$mine" | jget error)"
  else
    record "$label refused" FAIL "$side got: $mine"
  fi
  stop_daemon "$A"; stop_daemon "$B"
}

# ---- the compression rows ----------------------------------------------------

# make_corpus writes a 4 MiB log (every chunk packs) and a 4 MiB file with an
# mp4 header over random bytes (the sniff parks it: every chunk raw).
make_corpus() {
  [ -f "$WORK/corpus/bob.mp4" ] && return 0
  mkdir -p "$WORK/corpus"
  python3 -I - "$WORK/corpus" <<'PY'
import os, random, sys
d = sys.argv[1]
with open(os.path.join(d, "alice.log"), "w") as f:
    i = 0
    while f.tell() < 4 << 20:
        f.write("2026-11-07T10:%02d:%02d.%03dZ INFO alice read handle=%d offset=%d size=65536 lane=%s\n"
                % (i // 60 % 60, i % 60, i % 1000, i % 37, (i * 4096) % (1 << 30), ["tcp", "quic", "bridge"][i % 3]))
        i += 1
r = random.Random(7)
with open(os.path.join(d, "bob.mp4"), "wb") as f:
    f.write(b"\x00\x00\x00\x18ftypisom" + r.randbytes((4 << 20) - 12))
PY
}

# remote_name <daemon> <file> prints the name under which the daemon lists
# the peer's file, or nothing while the announce has not arrived.
remote_name() {
  kdc "$1" list | python3 -I -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    print(""); sys.exit(0)
n = [f["name"] for f in d.get("data", {}).get("files", []) if f.get("source") == "remote" and f["name"].lstrip("/") == sys.argv[1]]
print(n[0] if n else "")' "$2"
}

# packed_frames <daemon> prints the daemon's frames_packed counter (a tree
# build), or nothing for a build without the compression line.
packed_frames() { kdc "$1" status | jget data.compression.stats.frames_packed; }

# pull_check <row> <sharer> <puller> <file> <want> The puller pulls the sharer's
# file byte-exact; want is the sharer's counter change: packed, raw, or none (a
# tag without counters).
pull_check() {
  local row=$1 A=$2 B=$3 file=$4 want=$5
  local src="$WORK/corpus/$file" dst="$PEERS/$B/pulled-$file"
  local before after name="" i=0
  before="$(packed_frames "$A")"
  kdc "$A" add "$src" >/dev/null
  while [ $i -lt 100 ]; do
    name="$(remote_name "$B" "$file")"
    [ -n "$name" ] && break
    sleep 0.2; i=$((i + 1))
  done
  if [ -z "$name" ]; then record "$row" FAIL "$B never listed $file"; return; fi
  local out; out="$(kdc "$B" pull "$name" "$dst")"
  if [ "$(echo "$out" | jget ok)" != "True" ]; then record "$row" FAIL "pull: $(echo "$out" | tr '\n' ' ')"; return; fi
  if ! cmp -s "$src" "$dst"; then record "$row" FAIL "bytes differ after the pull of $file"; return; fi
  after="$(packed_frames "$A")"
  case "$want" in
    packed)
      if [ -z "$after" ] || [ "$after" -le "${before:-0}" ]; then
        record "$row" FAIL "$A packed no frame for $file (frames_packed $before -> $after)"; return
      fi ;;
    raw)
      if [ "${after:-0}" != "${before:-0}" ]; then
        record "$row" FAIL "$A packed frames for $file (frames_packed $before -> $after)"; return
      fi ;;
  esac
  record "$row" PASS "$B pulled $file from $A byte-exact, $A frames_packed ${before:-n/a} -> ${after:-n/a}"
}

# codec_caps <row> <daemon> <want 0|1> checks whether the peer the daemon
# sees advertises the three codec caps.
codec_caps() {
  local row=$1 name=$2 want=$3 caps
  caps="$(kdc "$name" peer-info | jget data.peer_caps)"
  local has=0
  echo "$caps" | grep -q '"zstd1"' && echo "$caps" | grep -q '"deflate"' && echo "$caps" | grep -q '"zero"' && has=1
  if [ "$has" != "$want" ]; then
    record "$row" FAIL "$name: peer_caps=$caps, codec caps expected=$want"; return 1
  fi
  return 0
}

# connect_local <creator> <joiner> <joiner-port> <creator-port> <creator-is-tree>
# <joiner-is-tree> pairs two daemons started in local mode.
connect_local() {
  local A=$1 B=$2 out
  kdc "$A" register "[::1]:$3" >/dev/null
  kdc "$B" register "[::1]:$4" >/dev/null
  out="$(connect_answering "$A" "$B" "$5" "$6")"
  [ "$(echo "$out" | head -1 | jget ok)" = "True" ] && [ "$(echo "$out" | tail -1 | jget ok)" = "True" ] && return 0
  echo "$out" | tr '\n' ' '
  return 1
}

# Both sides this tree with the default config: the peers see each other's
# codec caps, the log pulls in packed frames, the mp4 in raw ones.
pair_codec_on_on() {
  local A="codec-on-on-creator" B="codec-on-on-joiner" out
  make_corpus
  start_daemon "$A" "$BIN/kd-tree" 26701 26702 KD_LOCAL=1
  start_daemon "$B" "$BIN/kd-tree" 26801 26802 KD_LOCAL=1
  if ! out="$(connect_local "$A" "$B" 26801 26701 1 1)"; then
    record "codec on-on" FAIL "$out"; stop_daemon "$A"; stop_daemon "$B"; return
  fi
  if codec_caps "codec on-on caps" "$A" 1 && codec_caps "codec on-on caps" "$B" 1; then
    record "codec on-on caps" PASS "both sides advertise zstd1 deflate zero"
    pull_check "codec on-on log" "$A" "$B" alice.log packed
    pull_check "codec on-on mp4" "$A" "$B" bob.mp4 raw
  fi
  stop_daemon "$A"; stop_daemon "$B"
}

# This tree with the default config against a tag, the tree as creator or as
# joiner: the tag advertises no codec, the tree packs nothing for it, and the
# pull is byte-exact both ways.
pair_codec_on_tag() {
  local tag=$1 role=$2 out T G label
  make_corpus
  if [ "$role" = creator ]; then
    label="codec on-$tag"; T="$label-creator"; G="$label-joiner"
    start_daemon "$T" "$BIN/kd-tree" 26701 26702 KD_LOCAL=1
    start_daemon "$G" "$BIN/kd-$tag" 26801 26802 KD_LOCAL=1
    out="$(connect_local "$T" "$G" 26801 26701 1 0)" || { record "$label" FAIL "$out"; stop_daemon "$T"; stop_daemon "$G"; return; }
  else
    label="codec $tag-on"; G="$label-creator"; T="$label-joiner"
    start_daemon "$G" "$BIN/kd-$tag" 26701 26702 KD_LOCAL=1
    start_daemon "$T" "$BIN/kd-tree" 26801 26802 KD_LOCAL=1
    out="$(connect_local "$G" "$T" 26801 26701 0 1)" || { record "$label" FAIL "$out"; stop_daemon "$T"; stop_daemon "$G"; return; }
  fi
  if codec_caps "$label caps" "$T" 0; then
    record "$label caps" PASS "$tag advertises no codec cap"
    pull_check "$label $tag pulls" "$T" "$G" alice.log raw
    pull_check "$label tree pulls" "$G" "$T" alice.log none
  fi
  stop_daemon "$T"; stop_daemon "$G"
}

# One side off, by the environment or by its config file: it advertises no
# codec, so no frame is packed in either direction.
pair_codec_on_off() {
  local how=$1 off label A B out
  case "$how" in
    env) off="KD_COMPRESSION=off" ;;
    file) off="CONFIG_TOML=compression = false" ;;
  esac
  label="codec on-off($how)"; A="codec-on-off-$how-creator"; B="codec-on-off-$how-joiner"
  make_corpus
  start_daemon "$A" "$BIN/kd-tree" 26701 26702 KD_LOCAL=1
  start_daemon "$B" "$BIN/kd-tree" 26801 26802 KD_LOCAL=1 "$off"
  if ! out="$(connect_local "$A" "$B" 26801 26701 1 1)"; then
    record "$label" FAIL "$out"; stop_daemon "$A"; stop_daemon "$B"; return
  fi
  if codec_caps "$label caps" "$A" 0 && codec_caps "$label caps" "$B" 1; then
    record "$label caps" PASS "only the side left on advertises"
    pull_check "$label off pulls" "$A" "$B" alice.log raw
    pull_check "$label on pulls" "$B" "$A" alice.log raw
  fi
  stop_daemon "$A"; stop_daemon "$B"
}

# ---- run ----------------------------------------------------------------------

say "work directory $WORK"
build_tree
for v in $VERSIONS; do build_tag "$v"; done
[ -n "$OLD" ] && build_tag "$OLD"
start_relay

# this tree with itself
pair_internet "tree-tree" "$BIN/kd-tree" "$BIN/kd-tree" 1 1
pair_local    "tree-tree" "$BIN/kd-tree" "$BIN/kd-tree" 1 1

# this tree with every supported tag, both roles
for v in $VERSIONS; do
  pair_internet "tree-$v" "$BIN/kd-tree" "$BIN/kd-$v" 1 0
  pair_internet "$v-tree" "$BIN/kd-$v" "$BIN/kd-tree" 0 1
  pair_local    "tree-$v" "$BIN/kd-tree" "$BIN/kd-$v" 1 0
  pair_local    "$v-tree" "$BIN/kd-$v" "$BIN/kd-tree" 0 1
done

# compression: on both sides, against every tag in both roles, off on one side
pair_codec_on_on
for v in $VERSIONS; do
  pair_codec_on_tag "$v" creator
  pair_codec_on_tag "$v" joiner
done
pair_codec_on_off env
pair_codec_on_off file

# the refused tag, both roles
if [ -n "$OLD" ]; then
  pair_refused "tree-$OLD" "$BIN/kd-tree" "$BIN/kd-$OLD" creator
  pair_refused "$OLD-tree" "$BIN/kd-$OLD" "$BIN/kd-tree" joiner
fi

echo
echo "==== compat matrix ===="
cat "$RESULTS"
if [ "$FAILED" != 0 ]; then
  echo "FAILED; logs in $LOGS"
  exit 1
fi
echo "all rows passed"
