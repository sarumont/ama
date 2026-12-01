# syntax=docker/dockerfile:1

# AMA — Automated Media Archiver — full image (ama-base + MakeMKV)
#
# This image bundles every external tool the pipeline shells out to:
# makemkvcon, whipper, ffmpeg/ffprobe, mkvmerge/mkvpropedit, tesseract and
# pgsrip. Everything except MakeMKV lives in `ama-base` (Dockerfile.base);
# this file only adds MakeMKV on top of it. CI builds both and publishes this
# one as ghcr.io/sarumont/ama (.github/workflows/docker.yml).
#
# MakeMKV redistribution (#62): the MakeMKV EULA allows redistributing the
# Software "in its original unmodified form" and repackaging its Linux part
# for a distribution-specific package "as long as program files and this
# license remain unchanged". makemkv-bin ships a prebuilt makemkvcon that is
# installed byte-for-byte unchanged, and the EULA text is shipped at
# /opt/makemkv/share/doc/makemkv/EULA — the same approach as Flathub's and
# automatic-ripping-machine's MakeMKV packages.
#
# Each *user* still accepts the EULA, at container run time: MakeMKV is
# installed under /opt/makemkv, off PATH, and docker-entrypoint.sh only adds
# /opt/makemkv/bin to PATH when AMA_MAKEMKV_ACCEPT_EULA=yes. Without it the
# container still runs — CD ripping works — but Blu-ray ripping is disabled.
#
# To build locally instead of pulling (by default this pulls
# `ghcr.io/sarumont/ama-base:latest` for the FROM in stage 2):
#
#     docker build -t ama:latest .
#
# or fully from scratch, without trusting the published base:
#
#     docker build -f Dockerfile.base -t ama-base:local .
#     docker build --build-arg AMA_BASE_IMAGE=ama-base:local -t ama:latest .
#
# The MakeMKV license key is NEVER baked into the image; it is supplied at
# runtime via AMA_MAKEMKV_KEY (see docs/CONFIG.md).

ARG AMA_BASE_IMAGE=ghcr.io/sarumont/ama-base:latest


###############################################################################
# Stage 1 — MakeMKV
#
# makemkv-oss (GPL, source) + makemkv-bin (proprietary, redistribution-
# restricted) are downloaded from makemkv.com, verified against the GPG-signed
# sha256sums file published alongside them, and compiled here. Everything is
# staged into /out via DESTDIR so the final image gets the artifacts without
# any of the build toolchain.
#
# Approach follows automatic-ripping-machine's install_makemkv.sh, which in
# turn derives from tianon/dockerfiles' makemkv image (MIT).
###############################################################################
FROM debian:trixie-slim AS makemkv-builder

# MakeMKV beta builds stop working ~60 days after release. Bump this (and
# rebuild) when makemkvcon starts reporting an expired version:
#   docker build --build-arg MAKEMKV_VERSION=x.y.z ...
# makemkv.com moves superseded releases to /download/old/, so every download
# below falls back there — an older pin keeps building after a new release.
ARG MAKEMKV_VERSION=2.0.0

# "MakeMKV (signature) <support@makemkv.com>"
ARG MAKEMKV_GPG_KEY=2ECF23305F1FC0B32001673394E3083A18042697

RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        build-essential \
        ca-certificates \
        dirmngr \
        gnupg \
        libavcodec-dev \
        libavutil-dev \
        libexpat1-dev \
        libssl-dev \
        pkg-config \
        wget \
        zlib1g-dev; \
    rm -rf /var/lib/apt/lists/*

WORKDIR /build

# Fetch and verify the signed checksum manifest before touching any tarball.
RUN set -eux; \
    sums="makemkv-sha-${MAKEMKV_VERSION}.txt"; \
    wget -O sha256sums.txt.sig "https://www.makemkv.com/download/${sums}" \
        || wget -O sha256sums.txt.sig "https://www.makemkv.com/download/old/${sums}"; \
    GNUPGHOME="$(mktemp -d)"; export GNUPGHOME; \
    gpg --batch --keyserver hkps://keyserver.ubuntu.com --recv-keys "$MAKEMKV_GPG_KEY"; \
    gpg --batch --decrypt --output sha256sums.txt sha256sums.txt.sig; \
    gpgconf --kill all; \
    rm -rf "$GNUPGHOME" sha256sums.txt.sig

# makemkv-oss ships an autotools build (--disable-gui keeps Qt out entirely —
# AMA only ever drives makemkvcon). makemkv-bin has no configure; its Makefile
# gates on an interactive EULA prompt which we satisfy with the marker file —
# acceptance is the *user's*, enforced at run time (see header) — and only
# copies the prebuilt makemkvcon + data files; nothing in it is compiled.
#
# Both install under their own prefix, /opt/makemkv, in upstream's normal
# bin/lib/share layout — so makemkvcon finds its helpers (mmgplsrv, ...) and
# data (../share/MakeMKV) exactly as on any other install, while staying off
# PATH until the runtime EULA gate adds /opt/makemkv/bin. The EULA text ships
# alongside, as its redistribution clause requires.
RUN set -eux; \
    for ball in makemkv-oss makemkv-bin; do \
        tarball="${ball}-${MAKEMKV_VERSION}.tar.gz"; \
        wget -O "$tarball" "https://www.makemkv.com/download/${tarball}" \
            || wget -O "$tarball" "https://www.makemkv.com/download/old/${tarball}"; \
        sha256="$(grep "  ${ball}-${MAKEMKV_VERSION}[.]tar[.]gz$" sha256sums.txt | cut -d' ' -f1)"; \
        test -n "$sha256"; \
        echo "${sha256}  ${tarball}" | sha256sum -c -; \
        mkdir -p "$ball"; \
        tar -xf "$tarball" -C "$ball" --strip-components=1; \
        rm "$tarball"; \
        ( \
            cd "$ball"; \
            if [ -f configure ]; then \
                ./configure --prefix=/opt/makemkv --disable-gui; \
            else \
                mkdir -p tmp; \
                echo accepted > tmp/eula_accepted; \
                install -Dm644 src/eula_en_linux.txt /out/opt/makemkv/share/doc/makemkv/EULA; \
            fi; \
            make -j"$(nproc)" PREFIX=/opt/makemkv; \
            make install PREFIX=/opt/makemkv DESTDIR=/out; \
        ); \
        rm -rf "$ball"; \
    done; \
    rm -f sha256sums.txt; \
    test -x /out/opt/makemkv/bin/makemkvcon; \
    test -f /out/opt/makemkv/share/MakeMKV/appdata.tar; \
    test -f /out/opt/makemkv/share/doc/makemkv/EULA; \
    test -f /out/opt/makemkv/lib/libmakemkv.so.1


###############################################################################
# Stage 2 — final image: ama-base + MakeMKV
###############################################################################
FROM ${AMA_BASE_IMAGE} AS runtime

# ama-base does not set USER (the container starts as root; see
# docker-entrypoint.sh), so no USER switch is needed here either — apt-get
# below and the entrypoint's own PUID/PGID remap both require root.

# MakeMKV-specific runtime dependencies. Everything else the final image
# needs (whipper, ffmpeg, mkvtoolnix, tesseract, pgsrip, the ama binary, the
# ama user, docker-entrypoint.sh, ENV/HEALTHCHECK/ENTRYPOINT) already comes
# from ama-base. These three are here, not in ama-base, because nothing but
# MakeMKV (built from source, outside apt) needs them — apt already pulls in
# whatever whipper/ffmpeg/mkvtoolnix/tesseract need on their own:
#   - libexpat1, libssl3t64, zlib1g: makemkvcon links against these (its
#     builder stage installs the matching -dev/headers packages).
#   - default-jre-headless: MakeMKV's BD-J support (blues.jar, installed by
#     makemkv-bin) needs a JRE. It's the single largest package pulled in by
#     this whole image; drop it here if BD-J discs turn out not to matter.
RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        default-jre-headless \
        libexpat1 \
        libssl3t64 \
        zlib1g; \
    rm -rf /var/lib/apt/lists/*

# makemkvcon, mmgplsrv, mmccextr, libmakemkv/libdriveio/libmmbd, the MakeMKV
# appdata and EULA, built in stage 1. The libraries go on the loader path
# unconditionally (they're inert on their own); only bin/ is EULA-gated.
COPY --from=makemkv-builder /out/opt/makemkv/ /opt/makemkv/
RUN echo /opt/makemkv/lib > /etc/ld.so.conf.d/makemkv.conf && ldconfig
