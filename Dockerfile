# syntax=docker/dockerfile:1

# AMA — Automated Media Archiver — container image
#
# This image bundles every external tool the pipeline shells out to:
# makemkvcon, whipper, ffmpeg/ffprobe, mkvmerge/mkvpropedit, tesseract and
# pgsrip, plus the compiled `ama` binary. CI builds it on every PR and
# publishes it as ghcr.io/sarumont/ama on merge to main
# (.github/workflows/docker.yml).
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
# To build locally instead of pulling:
#
#     docker build -t ama:latest .
#
# The MakeMKV license key is NEVER baked into the image; it is supplied at
# runtime via AMA_MAKEMKV_KEY (see docs/CONFIG.md).


###############################################################################
# Stage 1 — pgsrip
#
# pgsrip is the PGS -> SRT driver used by internal/subtitle/ocr.go. It is a
# Python tool; it lives in its own venv so it cannot collide with whipper's
# system Python packages in the runtime image.
###############################################################################
FROM debian:trixie-slim AS pgsrip-builder

ARG PGSRIP_VERSION=0.1.12

RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates \
        python3 \
        python3-venv; \
    rm -rf /var/lib/apt/lists/*

RUN set -eux; \
    python3 -m venv /opt/pgsrip; \
    /opt/pgsrip/bin/pip install --no-cache-dir --upgrade pip; \
    /opt/pgsrip/bin/pip install --no-cache-dir "pgsrip==${PGSRIP_VERSION}"


###############################################################################
# Stage 2 — ama binary
#
# Static (CGO_ENABLED=0) so the runtime stage only has to carry the binary.
###############################################################################
FROM golang:1.27-trixie AS go-builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Release version for `ama --version` and manifests' ama_version (#73). CI
# passes the version scripts/next-version.sh computes; left empty, the binary
# reports manifest.Version's default, 0.0.0-dev.
ARG AMA_VERSION=
RUN ldflags='-s -w'; \
    if [ -n "$AMA_VERSION" ]; then \
        ldflags="$ldflags -X github.com/sarumont/ama/internal/manifest.Version=$AMA_VERSION"; \
    fi; \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="$ldflags" -o /out/ama ./cmd/ama


###############################################################################
# Stage 3 — MakeMKV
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
# Stage 4 — runtime
###############################################################################
FROM debian:trixie-slim AS runtime

# Tesseract language data bundled into the image. Per the resolution on #18 the
# set is fixed at build time and AMA fails fast if subtitle.ocr_languages names
# a language that is not present — nothing is installed at runtime.
#
# Default set (~35 MB): eng is mandatory; osd is tesseract's orientation/script
# detector; fra/spa ship on nearly every Region A retail Blu-ray; deu/ita cover
# the common Region B pressings; jpn covers anime releases. To bundle more,
# rebuild with e.g.
#   --build-arg TESSERACT_LANGS="eng osd fra deu spa ita jpn nld por swe"
# Package names are the Debian tesseract-ocr-<code> packages.
ARG TESSERACT_LANGS="eng osd fra deu spa ita jpn"

# whipper, pinned to an EXACT Debian package version rather than a bare
# `apt-get install whipper`. Two reasons:
#   1. Reproducibility — a bare install floats to whatever trixie's archive
#      currently carries, which can drift between builds.
#   2. #9 (internal/cd/whipper.go)'s output-parsing tests and fixtures under
#      internal/testutil/testdata/examples/whipper/ are explicitly "shaped
#      after whipper 0.10.0 `whipper cd info` output" — the Go code assumes
#      that CLI's output shape, so the image should ship exactly that.
# Debian trixie's archive carries whipper 0.10.0-5 (verified via
# sources.debian.org), which is both the current stable-release package and
# matches the 0.10.0 upstream version the fixtures were modeled on, so an
# apt version pin is sufficient here — no need for a separate from-source
# stage fetching an upstream GitHub release. The pin must be the exact
# installable BINARY package version, not just the source version: Debian's
# buildd can rebuild a package (a "binNMU", e.g. an ABI bump in a library it
# links against) without touching the source version, appending +bN to the
# binary version apt actually serves — trixie's archive currently serves
# whipper as 0.10.0-5+b3, and "whipper=0.10.0-5" (no suffix) is simply not an
# installable candidate, which fails the build rather than silently
# installing something else. If this drifts again (another binNMU, or a real
# point-release bump), find the current binary version with:
#   curl -s https://packages.debian.org/trixie/amd64/whipper/download | grep -o 'whipper_[^ ]*_amd64\.deb'
# and re-verify against #9's fixtures before bumping this ARG.
ARG WHIPPER_VERSION=0.10.0-5+b3

# MakeMKV's runtime dependencies are the last block below; apt pulls in
# whatever whipper/ffmpeg/mkvtoolnix/tesseract need on their own:
#   - libexpat1, libssl3t64, zlib1g: makemkvcon links against these (its
#     builder stage installs the matching -dev/headers packages).
#   - default-jre-headless: MakeMKV's BD-J support (blues.jar, installed by
#     makemkv-bin) needs a JRE. It's the single largest package pulled in by
#     this whole image; drop it here if BD-J discs turn out not to matter.
RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        eject \
        ffmpeg \
        gosu \
        mkvtoolnix \
        "whipper=${WHIPPER_VERSION}" \
        tesseract-ocr \
        $(for lang in $TESSERACT_LANGS; do echo "tesseract-ocr-$lang"; done) \
        python3 \
        libgl1 \
        libglib2.0-0t64 \
        default-jre-headless \
        libexpat1 \
        libssl3t64 \
        zlib1g; \
    rm -rf /var/lib/apt/lists/*

# makemkvcon, mmgplsrv, mmccextr, libmakemkv/libdriveio/libmmbd, the MakeMKV
# appdata and EULA, built in stage 3. The libraries go on the loader path
# unconditionally (they're inert on their own); only bin/ is EULA-gated.
COPY --from=makemkv-builder /out/opt/makemkv/ /opt/makemkv/
RUN echo /opt/makemkv/lib > /etc/ld.so.conf.d/makemkv.conf && ldconfig

COPY --from=pgsrip-builder /opt/pgsrip /opt/pgsrip
# Smoke-test pgsrip here, not in pgsrip-builder: its opencv-python dependency
# dlopens libGL/libxcb at import, which only this stage installs.
RUN ln -s /opt/pgsrip/bin/pgsrip /usr/local/bin/pgsrip && pgsrip --help >/dev/null

COPY --from=go-builder /out/ama /usr/local/bin/ama

# The container is started with `devices: - /dev/sr0:/dev/sr0`, and the device
# node keeps the host's owning GID. `ama` joins the stable Debian/Ubuntu
# `cdrom` GID (24) below. Every other distro (Arch's `optical`, Fedora's
# `cdrom`, ...) allocates that GID dynamically per install, so no value baked
# in at build time can be relied on — pass it at container-run-time instead
# via `group_add:` in compose (see docs/CONFIG.md):
#   group_add: ["<gid from `stat -c %g /dev/sr0` on the host>"]
#
# uid/gid 1000 are only the default. The container starts as root and
# docker-entrypoint.sh remaps `ama` to PUID/PGID (env, default 1000:1000)
# before dropping privileges — no build-time uid/gid can match every host
# (a root-owned NAS mount, a second local account, ...) any more than the
# cdrom GID above can, so it is a run-time remap for the same reason.
RUN set -eux; \
    groupadd -g 1000 ama; \
    useradd -u 1000 -g ama -G cdrom,video -m -d /home/ama -s /usr/sbin/nologin ama; \
    mkdir -p /config /media/library /tmp/ama; \
    chown -R ama:ama /config /media/library /tmp/ama

COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh

ENV AMA_CONFIG=/config/ama.yaml \
    HOME=/home/ama \
    LANG=C.UTF-8 \
    TESSDATA_PREFIX=/usr/share/tesseract-ocr/5/tessdata

# /config      — ama.yaml (bind mount)
# /media/library — movie + music output roots (bind mount)
WORKDIR /home/ama

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD curl -fsS "http://127.0.0.1:${AMA_WEB_PORT:-8080}/" >/dev/null || exit 1

# Root at start (see docker-entrypoint.sh); it drops to ama via gosu
# before exec'ing the daemon, so SIGTERM still reaches ama directly — gosu
# and the entrypoint script's own `exec` each replace the process image
# rather than forking, so ama ends up running as PID 1 in practice.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["/usr/local/bin/ama"]
