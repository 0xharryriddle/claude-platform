# Client Web UI: the Svelte build embedded in the Go BFF. Build context: the repo root.
FROM node:24-alpine AS ui
WORKDIR /src/web/ui
RUN corepack enable
COPY web/ui/package.json web/ui/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ui/ ./
RUN mkdir -p ../bff/dist && pnpm build

FROM golang:1.25-alpine AS bff
WORKDIR /src/web/bff
COPY web/bff/ ./
COPY --from=ui /src/web/bff/dist ./dist
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go build -p 2 -o /bff .

FROM alpine:3.22
RUN apk add --no-cache iproute2 jq
COPY --from=bff /bff /bff
COPY web/entrypoint.sh /entrypoint.sh
ENTRYPOINT ["/entrypoint.sh"]
