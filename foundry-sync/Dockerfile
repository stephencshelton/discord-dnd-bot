# Headless Playwright companion for Foundry VTT + discord-dnd-bridge.
#
# Uses Debian's packaged Chromium + playwright-core (skipping Playwright's
# bundled browser download) so the image stays lean and receives Debian
# security patches via `apt-get upgrade` for clean Trivy scans.
FROM node:22-bookworm-slim

RUN apt-get update \
    && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends \
        chromium \
        ca-certificates \
        fonts-liberation \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 pwuser \
    && useradd --uid 10001 --gid 10001 --create-home --shell /usr/sbin/nologin pwuser

WORKDIR /app

COPY package.json ./
RUN PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 npm install --omit=dev --no-audit --no-fund \
    && npm cache clean --force

COPY src ./src

# Point HOME at /tmp so Chromium/Playwright can create ephemeral runtime files
# even when the container runs as non-root UID 10001 in hardened K8s pods.
ENV NODE_ENV=production \
    PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium \
    HOME=/tmp

USER 10001:10001
EXPOSE 8088

ENTRYPOINT ["node", "src/index.mjs"]
