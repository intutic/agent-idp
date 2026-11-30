#!/bin/sh
mkdir -p /logs/verifier
if [ "$(cat /app/pong.txt 2>/dev/null)" = "+PONG" ]; then echo 1 > /logs/verifier/reward.txt; else echo 0 > /logs/verifier/reward.txt; fi
