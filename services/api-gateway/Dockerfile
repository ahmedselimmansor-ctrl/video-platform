# Shared build for the NestJS services.
#   docker build -f services/api-gateway/Dockerfile --build-arg SERVICE=api-gateway .

ARG SERVICE=api-gateway

# ---- deps ----
FROM node:22-bookworm-slim AS deps
ARG SERVICE
WORKDIR /app

# Manifests first so the install layer caches independently of source edits.
COPY services/${SERVICE}/package.json services/${SERVICE}/package-lock.json* ./
RUN npm ci --no-audit --no-fund

# ---- build ----
FROM node:22-bookworm-slim AS build
ARG SERVICE
WORKDIR /app

COPY --from=deps /app/node_modules ./node_modules
COPY services/${SERVICE}/ ./
RUN npm run build && npm prune --omit=dev

# ---- runtime ----
FROM node:22-bookworm-slim AS runtime
ARG SERVICE
WORKDIR /app

ENV NODE_ENV=production
# Node's default heap is sized for the host, not the cgroup, so a container
# limit smaller than the host's memory leads to an OOM-kill rather than a GC.
ENV NODE_OPTIONS="--max-old-space-size=768"

COPY --from=build /app/node_modules ./node_modules
COPY --from=build /app/dist ./dist
COPY --from=build /app/package.json ./

USER node
EXPOSE 3000

# node directly, not npm: npm forwards signals badly, so SIGTERM would not
# reach the process and every deploy would wait out the grace period.
CMD ["node", "dist/main.js"]
