# CtxVault container image.
#
#   docker build -t ctxvault:0.2.0 .
#   docker build --build-arg DRIVER_VERSIONS="postgres=v5.12.0 oracle=v2.8.24" -t ctxvault:custom .
#   docker build --build-arg BUILD_TAGS="no_oracle no_sqlserver" -t ctxvault:slim .
#
# The image runs as uid 65532 and keeps chunks in /var/lib/ctxvault, which
# must be a persistent volume: the addresses stored in the mapping databases
# point at the files there. It holds chunks only; the default SQLite mapping
# lives in /var/lib/ctxvault-mapping.
FROM golang:1.27-bookworm AS build
ARG VERSION=0.2.0
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
ARG DRIVER_VERSIONS=""
ARG BUILD_TAGS=""
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN if [ -n "$DRIVER_VERSIONS" ]; then sh scripts/drivers.sh set-many "$DRIVER_VERSIONS"; fi
RUN CGO_ENABLED=0 go build -trimpath -tags "$BUILD_TAGS" \
      -ldflags "-s -w -X github.com/snclabs/ctxvault/internal/version.Version=$VERSION -X github.com/snclabs/ctxvault/internal/version.Commit=$COMMIT -X github.com/snclabs/ctxvault/internal/version.Date=$BUILD_DATE" \
      -o /out/ctxvault ./cmd/ctxvault \
 && mkdir -p /out/data /out/mapping \
 && /out/ctxvault drivers

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=0.2.0
LABEL org.opencontainers.image.title="ctxvault" \
      org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.source="https://github.com/snclabs/ctxvault" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /out/ctxvault /usr/local/bin/ctxvault
COPY --from=build --chown=65532:65532 /out/data /var/lib/ctxvault
COPY --from=build --chown=65532:65532 /out/mapping /var/lib/ctxvault-mapping
COPY --chown=65532:65532 configs/container.yaml /etc/ctxvault/ctxvault.yaml
USER 65532:65532
ENV CTXVAULT_CONFIG=/etc/ctxvault/ctxvault.yaml
# Chunks only; the SQLite mapping (when used) has a volume of its own.
VOLUME ["/var/lib/ctxvault", "/var/lib/ctxvault-mapping"]
EXPOSE 8080 8443
HEALTHCHECK --interval=15s --timeout=5s --start-period=30s --retries=3 CMD ["/usr/local/bin/ctxvault", "health"]
ENTRYPOINT ["/usr/local/bin/ctxvault"]
CMD ["serve"]
