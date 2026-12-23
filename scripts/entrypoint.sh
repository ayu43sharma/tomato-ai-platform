#!/bin/sh
# With no REDIS_URL (the single-container deployment) run Redis alongside. It is
# only a cache, a queue and counters; budgets are rebuilt from Postgres.
set -e
if [ -z "$REDIS_URL" ]; then
  redis-server --port 6379 --bind 127.0.0.1 --save '' --appendonly no --maxmemory 64mb --maxmemory-policy volatile-lru --dir /tmp --daemonize yes
  export REDIS_URL=redis://127.0.0.1:6379/0
fi
exec tomato "$@"
