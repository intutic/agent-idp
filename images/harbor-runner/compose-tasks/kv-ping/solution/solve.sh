#!/bin/bash
python3 - <<'EOF'
import socket
with socket.create_connection(("kv", 6379), timeout=30) as s:
    s.sendall(b"PING\r\n")
    reply = s.recv(64).decode().splitlines()[0]
open("/app/pong.txt", "w").write(reply + "\n")
EOF
