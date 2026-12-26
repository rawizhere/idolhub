#!/bin/sh
set -e

if [ "$(id -u)" = "0" ]; then
  mkdir -p /data
  # profiles written by older images belong to root; a failed chown only prints a warning
  find /data ! -user camoufox -exec chown -h camoufox:camoufox {} + \
    || echo "warning: could not change the owner of /data; uid $(id -u camoufox) must be able to write there" >&2
  exec setpriv --reuid=camoufox --regid=camoufox --init-groups "$@"
fi

exec "$@"
