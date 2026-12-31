#!/usr/bin/env bash
# Runs the rTorrent that CI tests with, from the packages of $FROM: ubuntu,
# alpine, or arch. It answers at $RUNNER_TEMP/rtorrent/rpc.socket, and logs the
# groups that $LOG names. rtapi and rtelegram have the same script.
#
#   rtorrent.sh install   gets it
#   rtorrent.sh start     starts it, with the torrents it had when it stopped
#   rtorrent.sh stop      tells it to stop, and waits until it has
#   rtorrent.sh froze     succeeds if it froze through no fault of the tests, and
#                         ends it, so that they can start over with a new one
#   rtorrent.sh said      prints the end of what it said
set -euo pipefail

rt=$RUNNER_TEMP/rtorrent

# ask has rTorrent do a command, and prints its answer, for which it waits 20
# seconds at most.
ask() {
  python3 - "$rt/rpc.socket" "$@" <<'PYTHON'
import socket, sys, xmlrpc.client

body = xmlrpc.client.dumps(tuple(sys.argv[3:]), sys.argv[2]).encode()
headers = b"CONTENT_LENGTH\x00%d\x00SCGI\x001\x00" % len(body)
with socket.socket(socket.AF_UNIX) as rtorrent:
    rtorrent.settimeout(20)
    rtorrent.connect(sys.argv[1])
    rtorrent.sendall(b"%d:%s,%s" % (len(headers), headers, body))
    answer = b"".join(iter(lambda: rtorrent.recv(1 << 16), b""))
try:
    print(xmlrpc.client.loads(answer.partition(b"\r\n\r\n")[2])[0][0])
except xmlrpc.client.Fault as fault:
    sys.exit(f"{sys.argv[2:]}: {fault.faultString}")
PYTHON
}

running() { kill -0 "$(cat "$rt/rtorrent.pid")" 2> /dev/null; }

case $1 in
install)
  case $FROM in
  ubuntu)
    sudo apt-get update
    sudo apt-get install -y rtorrent
    ;;
  alpine) printf 'FROM alpine:edge\nRUN apk add --no-cache rtorrent\n' | docker build -q -t rtorrent - ;;
  arch) printf 'FROM archlinux\nRUN pacman -Syu --noconfirm rtorrent\n' | docker build -q -t rtorrent - ;;
  esac
  mkdir -p "$rt"
  # Recent versions buffer log output until shutdown unless asked to flush.
  open_log=log.open_file
  if [ "$FROM" = arch ]; then open_log=log.open_file.flush; fi
  cat > "$rt/rtorrent.rc" <<RC
directory.default.set = $rt/downloads
session.path.set = $rt/session
session.use_lock.set = no
network.scgi.open_local = $rt/rpc.socket
dht.mode.set = disable
protocol.pex.set = no
protocol.encryption.set = none
trackers.use_udp.set = no
system.daemon.set = true
$open_log = "log", $rt/rtorrent.log
RC
  ;;

start)
  mkdir -p "$rt/session" "$rt/downloads"
  rm -f "$rt/rpc.socket"
  run=()
  if [ "$FROM" != ubuntu ]; then
    # docker passes on the signal that stops rTorrent.
    run=(docker run --rm --name rtorrent --network host --user "$(id -u):$(id -g)" -e "HOME=$rt"
      -v "$RUNNER_TEMP:$RUNNER_TEMP" -v /tmp:/tmp rtorrent)
  fi
  # The command for the range of ports changed its name.
  "${run[@]}" rtorrent -n -p 50000-50010 -o import="$rt/rtorrent.rc" >> "$rt/output.log" 2>&1 < /dev/null &
  echo $! > "$rt/rtorrent.pid"
  for _ in $(seq 100); do
    [ ! -e "$rt/rpc.socket" ] || break
    sleep 0.1
  done
  if ! ask system.library_version > "$rt/version"; then
    cat "$rt/output.log"
    exit 1
  fi
  # A version refuses the names of groups that only others have.
  for group in ${LOG-}; do
    ask log.add_output "" "$group" log > /dev/null || continue
  done
  ;;

stop)
  # By its PID, as libtorrent names rTorrent's main thread, which renames the
  # process.
  kill -TERM "$(cat "$rt/rtorrent.pid")"
  for _ in $(seq 200); do
    running || exit 0
    sleep 0.1
  done
  echo "rTorrent did not stop"
  exit 1
  ;;

froze)
  # From 0.16.0 to 0.16.12, two of its threads can wait for each other for good:
  # https://github.com/rakshasa/rtorrent/issues/1778
  case $(cat "$rt/version") in
  0.16.? | 0.16.1[0-2]) ;;
  *) exit 1 ;;
  esac
  if ! running || ask system.pid > /dev/null 2>&1; then
    exit 1
  fi
  echo "::warning::rTorrent $(cat "$rt/version") froze by itself (rakshasa/rtorrent#1778), so the tests start over"
  docker kill rtorrent
  for _ in $(seq 100); do
    running || break
    sleep 0.1
  done
  rm -rf "$rt/session" "$rt/downloads"
  ;;

said)
  tail -n 50 "$rt/output.log"
  [ ! -e "$rt/rtorrent.log" ] || tail -n 400 "$rt/rtorrent.log"
  ;;

*)
  echo "usage: rtorrent.sh install|start|stop|froze|said"
  exit 2
  ;;
esac
