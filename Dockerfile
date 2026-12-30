# Cross-compiling from the build platform, so a multi-arch build needs no emulated toolchain.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETARCH
ARG version=dev
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X main.version=${version}" -o /out/thrashguard ./cmd/thrashguard

# The binary is static, so the image needs nothing else.
FROM scratch
# cgroup.kill is writable by the owner of the cgroup, which is root.
USER 0:0
COPY --from=build /out/thrashguard /thrashguard
ENTRYPOINT ["/thrashguard"]
