# Build a static cattail and run the rendezvous server from it.
#
# The build stage is pinned to the *build* platform and cross-compiles
# with GOOS/GOARCH rather than running under emulation. A multi-arch
# `docker buildx build --platform linux/amd64,linux/arm64` would
# otherwise run the arm64 Go toolchain under QEMU, which takes minutes
# rather than seconds. Go cross-compiles natively, so there is nothing
# to emulate.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src

# Dependencies first, so edits to the source do not refetch them.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Supplied by buildx for each --platform it is asked to build.
ARG TARGETOS
ARG TARGETARCH
# CGO off keeps the binary self-contained for the distroless runtime
# below; the symbol table and DWARF are of no use inside the image.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /cattail ./cmd/cattail

# The server identity lives here, and it has to outlive the container:
# the tailcat address is derived from it, so a lost key means every
# client needs the new address. Created in the build stage so that a
# volume mounted over it inherits nonroot ownership.
RUN mkdir -p /data

FROM gcr.io/distroless/static:nonroot
COPY --from=build /cattail /cattail
COPY --from=build --chown=nonroot:nonroot /data /data

USER nonroot:nonroot
VOLUME ["/data"]

# No EXPOSE: the forwarded ports are chosen by each client at runtime,
# not known when the image is built. Publish whatever the clients will
# ask for, e.g. `docker run -p 8080:8080 -v cattail:/data <image>`.
#
# --bind=0.0.0.0 rather than the 127.0.0.1 default: inside a container
# the network namespace is already the boundary, and a loopback-only
# listener could not be reached through -p at all.
ENTRYPOINT ["/cattail"]
CMD ["serve", "--key=/data/server.json", "--bind=0.0.0.0"]
