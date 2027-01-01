# syntax=docker/dockerfile:1

FROM python:3.13-slim

# Xvfb for virtual-headless mode, GTK/X/ALSA libs for the firefox binary.
RUN apt-get update && apt-get install -y --no-install-recommends \
    xvfb xauth \
    libgtk-3-0 libdbus-glib-1-2 libxt6 libasound2 \
    libx11-xcb1 libxcomposite1 libxdamage1 libxrandr2 libxkbcommon0 \
    libpango-1.0-0 libcairo2 libatk1.0-0 libatk-bridge2.0-0 \
    libcups2 libdrm2 libgbm1 libxfixes3 libnss3 \
    && rm -rf /var/lib/apt/lists/*

# Pinned: a new browser build changes the fingerprint that the saved Instagram session belongs to.
RUN pip install --no-cache-dir camoufox[geoip]==0.5.11 camoucat==0.5.12 camoucore==0.8.3 playwright==1.62.0 fastapi==0.168.5 uvicorn==0.58.0

# Xvfb creates its socket folder only as root, so make it here.
RUN useradd --create-home camoufox \
    && mkdir -p /data && chown camoufox:camoufox /data \
    && mkdir -m 1777 /tmp/.X11-unix

# Download the browser binary at build time, not on first start. Only root can write the fingerprint model that comes
# with it; the browser itself goes to the home folder of the runtime user.
ENV HOME=/home/camoufox
RUN python -m camoufox fetch official/159.0-beta.48 && chown -R camoufox:camoufox /home/camoufox

WORKDIR /app
COPY app.py .
COPY --chmod=755 entrypoint.sh .

EXPOSE 9100

HEALTHCHECK --interval=30s --timeout=5s --start-period=120s --retries=3 \
    CMD ["python", "-c", "import urllib.request; urllib.request.urlopen('http://localhost:9100/healthz', timeout=4)"]

# The entrypoint takes over /data from older images that ran as root, then drops to the camoufox user.
ENTRYPOINT ["/app/entrypoint.sh"]
# The short grace period leaves time to close the browser before docker kills the container.
CMD ["uvicorn", "app:app", "--host", "0.0.0.0", "--port", "9100", "--timeout-graceful-shutdown", "3"]
