#!/bin/sh
set -e

if [ "$(id -u)" = "0" ]; then
  mkdir -p /app/configs
  chown idolhub:idolhub /app/configs
  # a network share can be writable and still refuse chown, so a failure only prints a warning
  for dir in /app/downloads /app/thumbnails; do
    if [ -d "$dir" ] && ! su-exec idolhub test -w "$dir"; then
      chown idolhub:idolhub "$dir" || echo "warning: $dir is not writable by uid $(id -u idolhub)" >&2
    fi
  done
  exec su-exec idolhub "$@"
fi

exec "$@"
