# golang:1.26.12
FROM golang@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f AS builder
WORKDIR /workspace
COPY go.mod go.sum ./
COPY api/gen/go.mod api/gen/go.sum ./api/gen/
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /activator-proxy ./cmd/activator-proxy/

# gcr.io/distroless/static:nonroot
FROM gcr.io/distroless/static@sha256:1c2c046bc09ed40fad370b599a0b1ae7987f55b01e247cf27a7c27cd97e5bbc7
COPY --from=builder /activator-proxy /activator-proxy
USER 65532:65532
ENTRYPOINT ["/activator-proxy"]
