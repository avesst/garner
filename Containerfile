# garner container image: the static binary plus the tools rpm support
# needs (createrepo_c, rpmsign, gpg; design sections 9 and 10). Build with
# `docker build -f Containerfile .`; podman and buildah read it by default.
#
# The tools come from AlmaLinux 10, installed into an empty root, of which
# container/root.sh keeps only what garner runs and what that
# loads, plus bash for CI jobs that use the image to run garner upload.
# The rpm database stays, so image scanners see the packages. garner runs
# as UID and GID 999, fixed so that volumes keep matching across images.

FROM docker.io/library/golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=devel
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /garner ./cmd/garner

FROM docker.io/library/almalinux:10 AS root
RUN dnf -y --installroot=/rootfs --releasever=10 --setopt=install_weak_deps=0 \
      --setopt=tsflags=nodocs install \
      bash coreutils-single grep sed glibc-minimal-langpack ca-certificates \
      createrepo_c rpm-sign gnupg2 \
    && useradd --root /rootfs --system --uid 999 --user-group --home-dir /var/lib/garner garner
COPY container/root.sh /container-root.sh
RUN mkdir /slim && /container-root.sh /rootfs /slim

FROM scratch
COPY --from=root /slim /
COPY --from=build /garner /usr/local/bin/garner
LABEL org.opencontainers.image.source=https://github.com/avesst/garner \
      org.opencontainers.image.description="garner: signed apt and dnf repositories and an OCI registry" \
      org.opencontainers.image.licenses=0BSD
USER garner
VOLUME /var/lib/garner
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/garner"]
CMD ["serve", "--config", "/etc/garner/garner.yaml"]
