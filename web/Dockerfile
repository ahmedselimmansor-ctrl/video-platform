# ---- deps ----
FROM node:22-bookworm-slim AS deps
WORKDIR /app

COPY web/package.json web/package-lock.json* ./
RUN npm ci --no-audit --no-fund

# ---- build ----
FROM node:22-bookworm-slim AS build
WORKDIR /app

COPY --from=deps /app/node_modules ./node_modules
COPY web/ ./

# Baked into the client bundle at build time, so a change here needs a rebuild
# rather than just a redeploy.
ARG NEXT_PUBLIC_API_URL=https://api.video-platform.app
ARG NEXT_PUBLIC_SITE_URL=https://video-platform.app
ENV NEXT_PUBLIC_API_URL=${NEXT_PUBLIC_API_URL} \
    NEXT_PUBLIC_SITE_URL=${NEXT_PUBLIC_SITE_URL} \
    NEXT_TELEMETRY_DISABLED=1

RUN npm run build

# ---- runtime ----
FROM node:22-bookworm-slim AS runtime
WORKDIR /app

ENV NODE_ENV=production \
    NEXT_TELEMETRY_DISABLED=1 \
    PORT=3001

# `output: 'standalone'` produces a minimal server with only the modules that
# are actually reachable, rather than the whole node_modules tree.
COPY --from=build /app/.next/standalone ./
COPY --from=build /app/.next/static ./.next/static
COPY --from=build /app/public ./public

USER node
EXPOSE 3001

CMD ["node", "server.js"]
