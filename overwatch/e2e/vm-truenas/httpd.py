#!/usr/bin/env python3
# httpd.py — threaded static file server used to push binaries into the guest.
#
# Usage: httpd.py <dir> <port>
#
# The live ISO has no sshd/scp, but slirp user networking lets the guest reach
# the host at 10.0.2.2. tnvm.sh serves <run-dir> here so the guest can
# `curl http://10.0.2.2:<port>/<file>`. Threaded so a stalled guest connection
# cannot wedge the whole server (the single-threaded stdlib server can).
import http.server
import os
import socketserver
import sys

if len(sys.argv) < 3:
    print("usage: httpd.py <dir> <port>", file=sys.stderr)
    sys.exit(2)

directory = os.path.abspath(sys.argv[1])
port = int(sys.argv[2])
os.chdir(directory)


class Threaded(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True


http.server.SimpleHTTPRequestHandler.log_message = lambda *a, **k: None
Threaded(("0.0.0.0", port), http.server.SimpleHTTPRequestHandler).serve_forever()
