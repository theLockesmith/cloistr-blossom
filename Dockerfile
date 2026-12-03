FROM golang:1.27-bookworm AS builder
WORKDIR /go/src/app

# Install build dependencies for CGO (SQLite)
RUN apt-get update && apt-get install -y gcc libc6-dev && rm -rf /var/lib/apt/lists/*

# Copy go mod files first for better caching
COPY go.mod go.sum ./
RUN go mod download

# Build identity for /version.json. Declared after the dependency download so
# a new commit does not invalidate the module cache layer. The shared kaniko
# template passes these; -require fails the build if no commit is known.
ARG CI_COMMIT_SHA
ARG CI_COMMIT_REF_NAME
ARG CI_PIPELINE_ID

# Copy source and build
COPY . .
RUN LDF=$(go run git.aegis-hq.xyz/coldforge/cloistr-common/buildinfo/ldflags -require) && \
    CGO_ENABLED=1 go build -ldflags "-w -s $LDF" -o ./bin/blossom ./cmd/api/main.go && \
    CGO_ENABLED=1 go build -ldflags "-w -s $LDF" -o ./bin/blossom-rewrap-keys ./cmd/rewrap-keys

# Runtime image - need glibc for CGO
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y ca-certificates && rm -rf /var/lib/apt/lists/*

COPY --from=builder /go/src/app/bin/blossom /usr/local/bin/blossom
COPY --from=builder /go/src/app/bin/blossom-rewrap-keys /usr/local/bin/blossom-rewrap-keys
COPY --from=builder /go/src/app/db/migrations /app/db/migrations

# Create data directories
RUN mkdir -p /data/blobs /data/db

WORKDIR /app
EXPOSE 8000/tcp
CMD ["/usr/local/bin/blossom"]
