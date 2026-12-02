# syntax=docker/dockerfile:1

# Cross-compile on the build machine's own architecture, then copy the static
# binary into an image per target. No RUN in the final stage, so a multi-arch
# build needs no emulation: CI builds arm64 and amd64 on a Raspberry Pi runner
# in about the time of one native build.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/gpu-power ./cmd/gpu-power

# distroless/static carries the CA bundle the Proxmox API's public
# certificate is verified against, and nothing else: no shell, no package
# manager. nonroot is uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/gpu-power /gpu-power
USER 65532:65532
ENTRYPOINT ["/gpu-power"]
