#!/bin/sh
set -eu

DB=/data/scorecard.db
LITESTREAM_CONFIG=/etc/litestream.yml

if [ "${LITESTREAM_DISABLED:-0}" = "1" ]; then
  exec scorecard serve
fi

litestream restore -config "$LITESTREAM_CONFIG" \
  -if-db-not-exists -if-replica-exists "$DB"
exec litestream replicate -config "$LITESTREAM_CONFIG" -exec "scorecard serve"
