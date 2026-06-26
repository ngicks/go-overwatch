#!/usr/bin/env bash
# Drive the fanotify spike non-interactively against one mount point.
# Usage: sudo ./drive.sh <spike-binary> <mount-dir>
# Starts the spike, performs a scripted op sequence in <mount-dir>/fanspike,
# stops the spike, prints its captured output between BEGIN/END markers.
set -eu
SPIKE=$1
MNT=$2
DIR="$MNT/fanspike"
OUT=$(mktemp)

rm -rf "$DIR"; mkdir -p "$DIR"
"$SPIKE" "$MNT" >"$OUT" 2>&1 &
PID=$!
sleep 1
kill -0 "$PID" 2>/dev/null || { echo "spike died early:"; cat "$OUT"; exit 1; }

echo hello > "$DIR/a.txt"        # CREATE + MODIFY + CLOSE_WRITE
chmod 600 "$DIR/a.txt"           # ATTRIB
mv "$DIR/a.txt" "$DIR/b.txt"     # RENAME (paired old/new)
mkdir "$DIR/sub"                 # CREATE (ONDIR)
mv "$DIR/sub" "$DIR/sub2"        # RENAME (ONDIR)
rmdir "$DIR/sub2"                # DELETE (ONDIR)
rm "$DIR/b.txt"                  # DELETE
sleep 2                          # let the spike drain the queue

# TERM, not INT: bash runs async children with SIGINT ignored (no job
# control), and the spike installs no SIGINT handler, so INT would be lost
# and the wait below would hang forever.
kill -TERM "$PID"; wait "$PID" || true
echo "=== BEGIN $MNT ==="
cat "$OUT"
echo "=== END $MNT ==="
rm -f "$OUT"; rm -rf "$DIR"
