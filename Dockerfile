# Everything is pinned: images by digest, packages by snapshot.
FROM golang:1.27.5-alpine3.25@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS tools
WORKDIR /src
COPY go.mod ./
COPY netns netns
COPY proxy proxy
COPY sandbox sandbox
# Static: see sandbox/main.go.
RUN CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/ ./proxy ./sandbox

FROM bazelbuild/buildfarm-server:2.18.1@sha256:1735abf349ba8c2b87f3b279b31935db0d536c3ad2f78ff83f207502a1eb8a46 AS server

# The last release series of Redis with a BSD licence, built for a glibc older than Ubuntu 24.04's.
FROM redis:7.2.17-bookworm@sha256:8ee762cfc4d740ebe5f1371b108487a129cf5fd68b40156d183fc17f0ae512dc AS redis

# Ubuntu 24.04 with GCC 13, JDK 21 and the worker. Actions use what is installed here.
FROM bazelbuild/buildfarm-worker:2.18.1@sha256:185f7db23442ef7744a4f0f46aa666741a3be346edc8b7b64aa4e7091234d6e5
# For tests that run git. The snapshot pins it: Ubuntu's package list as it was at that moment.
RUN apt-get update --snapshot 20261212T000000Z \
  && apt-get install --snapshot 20261212T000000Z --yes --no-install-recommends git \
  && rm -rf /var/lib/apt/lists/*
# Fixed numbers: the files on the volume outlive the image.
RUN useradd --uid 2001 --user-group --no-create-home --shell /usr/sbin/nologin redis \
  && useradd --uid 2002 --user-group --no-create-home --shell /usr/sbin/nologin buildfarm \
  && useradd --uid 2003 --user-group --no-create-home --shell /usr/sbin/nologin keycheck \
  && useradd --uid 2004 --user-group --no-create-home --shell /usr/sbin/nologin action \
  && useradd --uid 2005 --user-group --no-create-home --shell /usr/sbin/nologin history
COPY --from=server /app/build_buildfarm/buildfarm-server_deploy.jar /opt/buildfarm-server.jar
COPY --from=redis /usr/local/bin/redis-server /usr/local/bin/redis-cli /usr/local/bin/
COPY --from=tools /out/proxy /usr/local/bin/proxy
COPY --from=tools --chown=root:buildfarm --chmod=4750 /out/sandbox /usr/local/bin/sandbox
COPY buildfarm.yml /etc/buildfarm.yml
COPY --chmod=755 start.sh /usr/local/bin/start
# Names all that can change a result: the installed packages, Buildfarm, its settings and the sandbox.
# start.sh empties the cache when it changes.
RUN sha256sum /var/lib/dpkg/status /app/build_buildfarm/*worker_deploy.jar /opt/buildfarm-server.jar \
  /etc/buildfarm.yml /usr/local/bin/sandbox > /etc/image-id
ENV IDLE_MINUTES=10
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/proxy", "listen", "/usr/local/bin/start"]
CMD []
