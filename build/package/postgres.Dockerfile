# syntax=docker/dockerfile:1

# PG_MAJOR must match the major version in POSTGRES_IMAGE; change both together.
ARG PG_MAJOR=18
ARG PGVECTORSCALE_VERSION=0.9.0
# Digest pins fix the base images, so PostgreSQL minor releases and Debian
# security updates arrive only by bumping these digests. The pgdg extension
# packages below are pinned too, but apt.postgresql.org keeps only recent
# builds: a rebuild without a warm layer cache fails once a pinned version
# leaves the index, and the fix is to bump that pin.
# .github/workflows/postgres-image-bump.yml refreshes these pins weekly in a
# pull request; merging it, or any change to this file or postgres-verify.sh,
# republishes the image.
ARG POSTGRES_IMAGE=postgres:18-trixie@sha256:64c8b0d31e4ab6ea665e8426ea406a94bf52de3c05b3a4a8bf713704eefa9328
ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

# Downloads and checksum checks run here so curl and unzip never enter the
# final image.
# The stage only downloads and checksums, so it runs on the build platform and
# never needs emulation. TARGETARCH still selects the assets.
FROM --platform=$BUILDPLATFORM ${DEBIAN_IMAGE} AS fetch

# The official releases have separate Linux binaries. This mapping is
# build-time only: Buildx selects TARGETARCH and the resulting multi-arch image
# manifest selects the matching image at the host. ob neither detects an
# architecture nor transfers a WAL-G binary.
ARG PG_MAJOR
ARG TARGETARCH
ARG WALG_VERSION=v3.0.8
ARG WALG_AMD64_SHA256=f30544c5ce93cf83b87578e3c4a2e9c0e0ffc3d160ef89ecddaf75f397d98deb
ARG WALG_ARM64_SHA256=794d1a81f0c27825a1603bd39c0f2cf5dd8bed7cc36b598ca05d8d963c3d5fcf
ARG PGVECTORSCALE_COMMIT=c66cae4b621664b68546587da9fafd80b791e643
ARG PGVECTORSCALE_VERSION
ARG PGVECTORSCALE_AMD64_SHA256=7a5450b81a7403ca20ff5e5a2f81aa13c81795ddd1fdfe9b986c42c48b12ed67
ARG PGVECTORSCALE_ARM64_SHA256=8d0916df999f082ceb3d019bdfa72f5df395c31b152f7906de59e429ee11edc7
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl unzip && \
    case "${TARGETARCH}" in \
        amd64) walg_asset="wal-g-pg-22.04-amd64"; walg_sha="${WALG_AMD64_SHA256}"; pgvectorscale_sha="${PGVECTORSCALE_AMD64_SHA256}" ;; \
        arm64) walg_asset="wal-g-pg-22.04-aarch64"; walg_sha="${WALG_ARM64_SHA256}"; pgvectorscale_sha="${PGVECTORSCALE_ARM64_SHA256}" ;; \
        *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac && \
    install -d /out/bin /out/deb /out/doc/pgvectorscale && \
    curl -fsSL "https://github.com/wal-g/wal-g/releases/download/${WALG_VERSION}/${walg_asset}" -o /out/bin/wal-g && \
    echo "${walg_sha}  /out/bin/wal-g" | sha256sum -c - && \
    chmod 0755 /out/bin/wal-g && \
    pgvectorscale_archive="pgvectorscale-${PGVECTORSCALE_VERSION}-pg${PG_MAJOR}-${TARGETARCH}.zip" && \
    curl -fsSL \
        "https://github.com/timescale/pgvectorscale/releases/download/${PGVECTORSCALE_VERSION}/${pgvectorscale_archive}" \
        -o "/tmp/${pgvectorscale_archive}" && \
    echo "${pgvectorscale_sha}  /tmp/${pgvectorscale_archive}" | sha256sum -c - && \
    unzip -j "/tmp/${pgvectorscale_archive}" \
        "pgvectorscale-postgresql-${PG_MAJOR}_${PGVECTORSCALE_VERSION}-Linux_${TARGETARCH}.deb" \
        -d /out/deb && \
    curl -fsSL \
        "https://raw.githubusercontent.com/timescale/pgvectorscale/${PGVECTORSCALE_COMMIT}/LICENSE" \
        -o /out/doc/pgvectorscale/LICENSE && \
    curl -fsSL \
        "https://raw.githubusercontent.com/timescale/pgvectorscale/${PGVECTORSCALE_COMMIT}/NOTICE" \
        -o /out/doc/pgvectorscale/NOTICE && \
    echo "df34f0384d53261f4dc47b3d834a13b570f177b8ab1c8a00266a98f30de2e117  /out/doc/pgvectorscale/LICENSE" | sha256sum -c - && \
    echo "4e204f7b0aa175af0a3b38c3bc56852954adf0110e25babe94eab6e35eeef114  /out/doc/pgvectorscale/NOTICE" | sha256sum -c -

# pgvector compiles against the same server image it ships in. Only the files
# `make install` produces are copied out: the library, its LLVM bitcode, SQL
# scripts, and pgvector's own headers (which other extensions build against).
# The compiler, binutils, clang/LLVM, and postgresql-server-dev never reach the
# final image.
FROM ${POSTGRES_IMAGE} AS pgvector-build

ARG PG_MAJOR
ARG PGVECTOR_COMMIT=8ee86c96f0fd72390f890aa8a336fda6d3ab4c6c
ARG PGVECTOR_VERSION=0.8.6
RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        build-essential \
        postgresql-server-dev-${PG_MAJOR}
# The full commit is immutable. BuildKit checks out that exact source instead
# of trusting a movable release tag.
ADD https://github.com/pgvector/pgvector.git#${PGVECTOR_COMMIT} /src/pgvector
WORKDIR /src/pgvector
RUN make OPTFLAGS="" && \
    make install DESTDIR=/out && \
    grep -Fqx "default_version = '${PGVECTOR_VERSION}'" vector.control && \
    install -d /out/usr/share/doc/pgvector && \
    install -m 0644 LICENSE README.md /out/usr/share/doc/pgvector/ && \
    printf '%s\n' "${PGVECTOR_VERSION}" > /out/usr/share/doc/pgvector/VERSION

FROM ${POSTGRES_IMAGE}

ARG PG_MAJOR
ARG TARGETARCH
ARG PGVECTORSCALE_VERSION
ARG POSTGIS_PACKAGE_VERSION=3.7.0+dfsg-2.pgdg13+1
ARG PG_CRON_PACKAGE_VERSION=1.6.8-2.pgdg13+1
ARG PGAUDIT_PACKAGE_VERSION=18.1-1.pgdg13+1
ARG PG_REPACK_PACKAGE_VERSION=1.5.3-3.pgdg13+1
ARG PG_PARTMAN_PACKAGE_VERSION=5.5.1-1.pgdg13+1
ARG HYPOPG_PACKAGE_VERSION=1.4.5-2.pgdg13+1

LABEL org.opencontainers.image.source="https://github.com/labstack/onebox" \
      org.opencontainers.image.description="PostgreSQL for Onebox-managed applications" \
      org.opencontainers.image.licenses="PostgreSQL AND GPL-2.0-or-later"

COPY --from=fetch /out/bin/wal-g /usr/local/bin/wal-g
COPY --from=fetch /out/doc/ /usr/share/doc/
COPY --from=pgvector-build /out/ /

# The pgvectorscale package is bind-mounted, not copied, so the .deb never
# lands in an image layer. ca-certificates is explicit: the base image does not
# ship a CA bundle, and WAL-G needs one to reach object storage over TLS.
RUN --mount=type=bind,from=fetch,source=/out/deb,target=/tmp/pgvectorscale \
    apt-get update && \
    apt-mark hold locales && \
    apt-get install -y --no-install-recommends \
        ca-certificates \
        postgresql-${PG_MAJOR}-postgis-3=${POSTGIS_PACKAGE_VERSION} \
        postgresql-${PG_MAJOR}-cron=${PG_CRON_PACKAGE_VERSION} \
        postgresql-${PG_MAJOR}-pgaudit=${PGAUDIT_PACKAGE_VERSION} \
        postgresql-${PG_MAJOR}-repack=${PG_REPACK_PACKAGE_VERSION} \
        postgresql-${PG_MAJOR}-partman=${PG_PARTMAN_PACKAGE_VERSION} \
        postgresql-${PG_MAJOR}-hypopg=${HYPOPG_PACKAGE_VERSION} \
        "/tmp/pgvectorscale/pgvectorscale-postgresql-${PG_MAJOR}_${PGVECTORSCALE_VERSION}-Linux_${TARGETARCH}.deb" && \
    grep -Fqx "default_version = '${PGVECTORSCALE_VERSION}'" \
        "/usr/share/postgresql/${PG_MAJOR}/extension/vectorscale.control" && \
    apt-mark unhold locales && \
    rm -rf /var/lib/apt/lists/*
