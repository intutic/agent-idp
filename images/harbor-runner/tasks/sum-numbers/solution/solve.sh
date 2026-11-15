#!/bin/sh
mkdir -p /app && seq 1 100 > /app/numbers.txt
python3 -c "print(sum(int(l) for l in open('/app/numbers.txt')))" > /app/sum.txt
