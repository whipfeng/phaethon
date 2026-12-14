#!/bin/bash
# Stall hunter for an 8-stream mesh path between a Windows client and a peer.
#
# Runs 8 parallel scp pulls on the client, watches the summed file sizes, and on
# a flat period (>6s without progress, not all files complete) captures the state
# of the involved nodes plus a goroutine dump.
#
# All environment-specific values are supplied via environment variables; the
# script intentionally contains no real hosts, IPs, ports or credentials.
#
#   STALL_TEMP        local temp dir (e.g. C:\temp)
#   STALL_CERT        admin client certificate path
#   STALL_KEY         admin client private key path
#   STALL_KEY_FILE    SSH private key path
#   STALL_PEER        peer node domain (e.g. node-b.phn)
#   STALL_PKG         package path on the peer
#   STALL_QG_HOST     console base URL for the transit node (e.g. https://node-a.phn, mesh domain always 443)
#   STALL_LOCAL_HOST  console base URL for the local node (e.g. https://127.0.0.1:39999)
#   STALL_PEER_RESOLVE optional curl --resolve value (e.g. node-b.phn:443:<ip>)
#
# Usage: bash stallhunt.sh <run-id>
# Output: <STALL_TEMP>/stall_report.txt on a stall.
R="${1:-1}"
TMP="${STALL_TEMP:-/tmp}"
P="${STALL_PKG:?STALL_PKG is required}"
K="${STALL_KEY_FILE:?STALL_KEY_FILE is required}"
C="${STALL_CERT:?STALL_CERT is required}"
CK="${STALL_KEY:?STALL_KEY is required}"
PEER="${STALL_PEER:?STALL_PEER is required}"
QG="${STALL_QG_HOST:?STALL_QG_HOST is required}"
LOCAL="${STALL_LOCAL_HOST:?STALL_LOCAL_HOST is required}"
SIZE="${STALL_SIZE:-0}"
cd "$TMP" || exit 1
rm -f "st${R}"?.bin "$TMP/stall_report.txt"
for i in 1 2 3 4 5 6 7 8; do
  timeout 600 scp -O -q -P 22 -i "$K" \
    -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    "<user>@${PEER}:$P" "$TMP/st${R}${i}.bin" &
done
prev=-1; flat=0
while true; do
  sum=0; full=0; list=""
  for f in "$TMP"/st${R}?.bin; do
    s=$(stat -c %s "$f" 2>/dev/null || echo 0)
    sum=$((sum+s)); list="$list $s"
    [ "$s" = "$SIZE" ] && full=$((full+1))
  done
  if [ "$full" = "8" ]; then echo "ALL_DONE R=$R"; break; fi
  if [ "$sum" = "$prev" ]; then flat=$((flat+1)); else flat=0; fi
  prev=$sum
  if [ "$flat" -ge 3 ]; then
    {
      echo "STALL $(date) R=$R sum=$sum files=$list"
      echo "===PEER"
      curl -sk -m 8 ${STALL_PEER_RESOLVE:+--resolve "$STALL_PEER_RESOLVE"} --cert "$C" --key "$CK" "https://${PEER}:39999/api/mesh" | tr ',' '\n' | grep -E 'retransmits|segments_sent|dsack|timeouts'
      echo "===PEER_SSH"
      curl -sk -m 8 ${STALL_PEER_RESOLVE:+--resolve "$STALL_PEER_RESOLVE"} --cert "$C" --key "$CK" "https://${PEER}:39999/api/mesh" | tr '}' '\n' | grep '"localPort":22' | head -6
      echo "===TRANSIT"
      curl -sk -m 8 --cert "$C" --key "$CK" "$QG/api/mesh" | tr ',' '\n' | grep -E 'DataDrops|transitFastPath|uturnCount|meshInboundDrops|tunWriteDrops'
      echo "===TRANSIT_PEERS"
      curl -sk -m 8 --cert "$C" --key "$CK" "$QG/api/mesh" | tr '}' '\n' | grep -oE '"nodeId":"[^"]+"[^}]*' | head -4
      echo "===LOCAL"
      curl -sk -m 8 --cert "$C" --key "$CK" "$LOCAL/api/mesh" | tr ',' '\n' | grep -E 'DataDrops|meshInboundDrops|tunWriteDrops'
      echo "===GORO"
      curl -sk -m 10 --cert "$C" --key "$CK" "$QG/debug/pprof/goroutine?debug=1" -o "$TMP/goro_stall.txt"
      grep -c '^goroutine' "$TMP/goro_stall.txt"
      grep '^goroutine' "$TMP/goro_stall.txt" | sed 's/.*\[//; s/\].*//' | sed 's/, [0-9]* minutes//' | sort | uniq -c | sort -rn | head -12
    } > "$TMP/stall_report.txt" 2>&1
    # Stop the transfers so the caller can inspect/capture further immediately.
    [ -n "$pids" ] && kill $pids 2>/dev/null
    echo "STALL_REPORTED R=$R"
    break
  fi
  sleep 2
done
wait
