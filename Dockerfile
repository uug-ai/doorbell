# syntax=docker/dockerfile:1.7
# Hardened image: static binary on scratch, runs as 65532, read-only root.
# Built by uug-ai/workflows release-create (hardened, profile standalone).
# State (checkpoint, downloads, upload resume state) lives in /data: mount a
# volume there so it survives restarts.

FROM golang:1.26.11-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS builder

ENV GOTOOLCHAIN=local

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY cmd/ ./cmd/
COPY internal/ ./internal/
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    test "$(go env GOVERSION)" = go1.26.11 && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build \
    -mod=readonly -trimpath -buildvcs=false \
    -tags timetzdata,netgo \
    -ldflags "-w -buildid= -X main.version=${VERSION}" \
    -o /out/main ./cmd/doorbell
RUN install -d -m 0755 /out/runtime /out/runtime/etc /out/runtime/etc/ssl /out/runtime/etc/ssl/certs && \
    install -m 0444 /etc/ssl/certs/ca-certificates.crt /out/runtime/etc/ssl/certs/ca-certificates.crt && \
    install -d -m 0755 /out/data

FROM builder AS test
RUN --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    test -z "$(gofmt -l cmd internal)" && \
    go vet -tags=timetzdata,netgo ./... && \
    go test -p=1 -mod=readonly -tags=timetzdata,netgo ./... && \
    CGO_ENABLED=1 go test -p=1 -race -mod=readonly -tags=timetzdata,netgo ./... && \
    /out/main version && \
    go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -tags=timetzdata,netgo ./... && \
    go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -mode=binary /out/main

FROM scratch
ARG VERSION=dev
ARG REVISION=unknown
ARG CREATED
LABEL org.opencontainers.image.title="doorbell" \
      org.opencontainers.image.description="Forwards Google Nest doorbell and camera event clips to Kerberos Vault or Kerberos Hub" \
      org.opencontainers.image.source="https://github.com/uug-ai/doorbell" \
      org.opencontainers.image.vendor="UUG.AI" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.created="${CREATED}"
COPY --from=builder --chown=0:0 /out/runtime/ /
COPY --from=builder --chown=0:0 --chmod=0555 /out/main /app/main
# The only writable path; a volume mounted here keeps the runtime user's
# ownership.
COPY --from=builder --chown=65532:65532 /out/data /data

ENV DOORBELL_DATA_DIR=/data
VOLUME ["/data"]

USER 65532:65532
WORKDIR /app

# Runs `doorbell run`: polls the Google account's Nest cameras and forwards new
# event clips. No ports are served.
ENTRYPOINT ["/app/main"]
