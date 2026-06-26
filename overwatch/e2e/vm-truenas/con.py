#!/usr/bin/env python3
# con.py — persistent client for the qemu serial unix socket.
#
# Usage: con.py <run-dir>
#
# The TrueNAS installer ISO has no sshd in its live environment, so the only
# way in is the serial console. This bridge:
#   - connects to <run-dir>/console.sock (qemu -serial chardev socket)
#   - appends everything received to <run-dir>/console.log (and mirrors stdout)
#   - reads a control FIFO <run-dir>/ctl; each line is sent to the console:
#       * a normal line is sent verbatim followed by CR (i.e. "enter")
#       * a line starting with "RAW:" sends the remainder with Python escape
#         processing and no trailing CR, e.g.
#             RAW:\x1b[B   -> Down arrow
#             RAW:\r       -> Enter
#             RAW:\x03     -> Ctrl-C
#
# tnvm.sh drives this; you rarely call it directly.
import os
import socket
import sys
import threading
import time

if len(sys.argv) < 2:
    print("usage: con.py <run-dir>", file=sys.stderr)
    sys.exit(2)

run = os.path.abspath(sys.argv[1])
sock_path = os.path.join(run, "console.sock")
log_path = os.path.join(run, "console.log")
ctl_path = os.path.join(run, "ctl")

s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
for _ in range(120):
    try:
        s.connect(sock_path)
        break
    except OSError:
        time.sleep(0.5)
else:
    print("con.py: could not connect to", sock_path, file=sys.stderr)
    sys.exit(1)

logf = open(log_path, "ab", buffering=0)


def reader():
    while True:
        try:
            data = s.recv(4096)
        except OSError:
            return
        if not data:
            return
        logf.write(data)
        sys.stdout.buffer.write(data)
        sys.stdout.flush()


threading.Thread(target=reader, daemon=True).start()

if not os.path.exists(ctl_path):
    os.mkfifo(ctl_path)

while True:
    # Reopening per writer is intentional: each `echo ... > ctl` delivers one
    # batch of lines, then we loop and wait for the next writer.
    with open(ctl_path) as f:
        for line in f:
            line = line.rstrip("\n")
            if line.startswith("RAW:"):
                payload = line[4:].encode().decode("unicode_escape").encode("latin-1")
            else:
                payload = line.encode() + b"\r"
            s.sendall(payload)
            logf.write(b"\n>>> SENT: " + repr(payload).encode() + b"\n")
