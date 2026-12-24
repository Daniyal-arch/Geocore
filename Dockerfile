# One image for every role (ROLE=all | poller | api).
#
# Stage 1 builds the frontend, stage 2 the static Go binary, stage 3 is
# distroless: no shell, no package manager, a non-root user. The binary probes
# itself for health checks (`server healthcheck`), because there is no curl.

FROM node:22-alpine AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run typecheck && npm run build

FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
# CGO off: a static binary that runs on distroless/static.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server \
 && mkdir -p /out/data/cache

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /data
COPY --from=build --chown=nonroot:nonroot /out/data /data
COPY --from=build /out/server /server
COPY --from=web /web/dist /web
ENV ADDR=:8080 \
    WEB_DIR=/web \
    ROLE=all
EXPOSE 8080
USER nonroot:nonroot
HEALTHCHECK --interval=10s --timeout=4s --start-period=20s --retries=3 CMD ["/server", "healthcheck"]
ENTRYPOINT ["/server"]
