# Build stage
FROM --platform=$BUILDPLATFORM mcr.microsoft.com/oss/go/microsoft/golang:1.26.12 AS builder
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /workspace

# Cache dependencies
COPY go.mod go.sum ./
RUN go mod download

# Build
COPY cmd/ cmd/
COPY pkg/ pkg/
RUN GOEXPERIMENT=nosystemcrypto CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -o gpu-node-mocker ./cmd/gpu-node-mocker

# Runtime stage
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/gpu-node-mocker .
USER 65532:65532
ENTRYPOINT ["/gpu-node-mocker"]
