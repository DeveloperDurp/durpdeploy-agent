# syntax=harbor.durp.info/dockerhub/docker/dockerfile:1
# Tests need real local Unix sockets, bind mounts, and a rootless user manager.
# This image runs as a disposable systemd container inside each job's DinD service.
FROM harbor.durp.info/dockerhub/library/golang:1.27.5-bookworm AS go
WORKDIR /ci-tools-src
COPY .gitlab/ci/go.mod .gitlab/ci/go.sum ./
ARG GOPROXY
RUN CGO_ENABLED=0 GOBIN=/ci-tools go install -mod=readonly \
      gotest.tools/gotestsum github.com/boumenot/gocover-cobertura
FROM harbor.durp.info/dockerhub/library/docker:29-dind AS docker
FROM harbor.durp.info/dockerhub/library/ubuntu:26.04

# hadolint ignore=DL3008
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      bash ca-certificates curl dbus dbus-user-session diffutils findutils gcc \
      git gzip iproute2 iptables libcap2-bin libc6-dev libpam-systemd make \
      nodejs npm passt podman procps python3 python3-coverage python3-pytest \
      python3-yaml skopeo slirp4netns systemd systemd-sysv tar uidmap \
      util-linux && \
    rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
COPY --from=go /ci-tools/ /usr/local/bin/
COPY --from=docker /usr/local/bin/ /usr/local/bin/
COPY --from=docker /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/
ENV PATH=/usr/local/go/bin:$PATH
ENV container=docker

# The rootless mapping helpers need only their respective ID-mapping capability.
RUN chmod 0755 /usr/bin/newuidmap /usr/bin/newgidmap && \
    setcap cap_setuid=ep /usr/bin/newuidmap && \
    setcap cap_setgid=ep /usr/bin/newgidmap && \
    if id -u ubuntu >/dev/null 2>&1; then userdel -r ubuntu; fi && \
    useradd --create-home --uid 1000 --shell /bin/bash ci && \
    printf 'ci:100000:65536\n' > /etc/subuid && \
    printf 'ci:100000:65536\n' > /etc/subgid && \
    mkdir -p /etc/systemd/system/user@.service.d /etc/containers \
      /var/lib/systemd/linger && \
    touch /var/lib/systemd/linger/ci && \
    printf '[Service]\nDelegate=cpu cpuset io memory pids\n' \
      > /etc/systemd/system/user@.service.d/delegate.conf && \
    printf '[storage]\ndriver="vfs"\n' > /etc/containers/storage.conf && \
    printf '[engine]\ncgroup_manager="systemd"\nevents_logger="file"\n' \
      > /etc/containers/containers.conf && \
    mkdir -p /etc/containers/registries.conf.d && \
    printf '[[registry]]\nprefix="docker.io"\nlocation="harbor.durp.info/dockerhub"\n' \
      > /etc/containers/registries.conf.d/harbor.conf
WORKDIR /workspace
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
