# syntax=docker/dockerfile:1

# Build on the host platform and cross-compile for the target, so multi-arch
# images need no QEMU for the Go toolchain.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build

WORKDIR /src
ENV CGO_ENABLED=0

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags "-s -w -X github.com/Miku0139oao/go-agent/internal/cli.BuildVersion=${VERSION}" \
    -o /out/go-agent ./cmd/agent

# A directory owned by nonroot for the agent home. A named volume mounted at
# /home/nonroot/.go-agent inherits this ownership when Docker first
# initializes it, so the nonroot user can create state.db and config there.
RUN mkdir -p /out/home && chown 65532:65532 /out/home

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/go-agent /go-agent
COPY --from=build --chown=65532:65532 /out/home /home/nonroot/.go-agent

USER nonroot:nonroot
ENTRYPOINT ["/go-agent"]
# A resident command that runs with an empty home: the cron scheduler only.
# Override with e.g. `gateway start` after enabling adapters in config.yaml.
CMD ["gateway", "start", "--cron-only"]
