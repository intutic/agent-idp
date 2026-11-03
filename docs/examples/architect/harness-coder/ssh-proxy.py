#!/usr/bin/env python3
"""ssh ProxyCommand: tunnel host:port through the sandbox's HTTP CONNECT egress proxy (HTTPS_PROXY)."""
import os
import select
import socket
import sys
import urllib.parse

host, port = sys.argv[1], int(sys.argv[2])
proxy = urllib.parse.urlparse(os.environ.get("HTTPS_PROXY") or os.environ.get("https_proxy") or os.environ.get("HTTP_PROXY") or "")
if not proxy.hostname:
    sys.exit("ssh-proxy: no HTTPS_PROXY in the environment")
s = socket.create_connection((proxy.hostname, proxy.port or 3128), timeout=20)
s.sendall(f"CONNECT {host}:{port} HTTP/1.1\r\nHost: {host}:{port}\r\n\r\n".encode())
buf = b""
while b"\r\n\r\n" not in buf:
    chunk = s.recv(4096)
    if not chunk:
        sys.exit("ssh-proxy: proxy closed during CONNECT")
    buf += chunk
head, _, rest = buf.partition(b"\r\n\r\n")
if b" 200" not in head.split(b"\r\n")[0]:
    sys.exit("ssh-proxy: " + head.split(b"\r\n")[0].decode(errors="replace"))
s.settimeout(None)
out = sys.stdout.buffer
if rest:
    out.write(rest)
    out.flush()
fd_in = sys.stdin.fileno()
while True:
    r, _, _ = select.select([s, fd_in], [], [])
    if s in r:
        data = s.recv(65536)
        if not data:
            break
        out.write(data)
        out.flush()
    if fd_in in r:
        data = os.read(fd_in, 65536)
        if not data:
            break
        s.sendall(data)
