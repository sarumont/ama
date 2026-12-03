# AMA — Automated Media Archiver

AMA is a self-hosted, archival-focused media ripping pipeline for Blu-ray discs
and CDs. It is designed around **preservation first** — no transcoding, no
lossy re-encoding. MKV streams are kept bit-perfect from the source disc.

AMA is **not** a download manager or a Sonarr/Radarr replacement. It is the
missing link between a physical disc and a well-organized Plex/Jellyfin library.

## Features

- **Blu-ray** — MakeMKV-based ripping with intelligent title selection
- **CD** — whipper-based ripping with AccurateRip verification and FLAC output
- **Disc identification** — BDMV metadata + TMDB fuzzy matching with manual
  confirmation step
- **Subtitle handling** — PGS track analysis, forced-track detection, and
  PGS → SRT OCR conversion (tesseract-backed)
- **Radarr integration** — automatic add + import scan trigger (Sonarr/TV is
  planned, not yet wired)
- **JSON manifest** — every rip produces a structured manifest for audit,
  downstream tooling, and extras sorting workflows
- **Simple web UI** — disc queue, identification confirmation, rip history

## Non-Goals (v1)

- Transcoding or re-encoding of any kind
- DVD ripping (planned for v2)
- TV series / Sonarr (separate path, planned)
- UHD (4K) and 3D Blu-ray
- Automated extras classification (handled by separate workflow)

## Architecture

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for full design documentation.

## Requirements

AMA runs as a single Docker container. The image bundles every external tool
the pipeline needs:

- MakeMKV (licensed)
- whipper
- ffmpeg / ffprobe
- tesseract-ocr — PGS subtitle OCR
- mkvtoolnix >= 74 — mkvpropedit / mkvmerge for subtitle muxing (mkvmerge's
  `--forced-display-flag`/`--default-track-flag` options were added in v74;
  older versions reject them and every mux fails)

Building this container image is itself a project deliverable. CI publishes
it as `ghcr.io/sarumont/ama`. MakeMKV ships unmodified with its EULA, as its license
permits; each user accepts the EULA at run time by setting
`AMA_MAKEMKV_ACCEPT_EULA=yes` — without it, Blu-ray ripping is disabled. See
[docs/CONFIG.md](docs/CONFIG.md) for running it and for building locally.

## Configuration

See [docs/CONFIG.md](docs/CONFIG.md) for full configuration reference, and
[docker-compose.example.yml](docker-compose.example.yml) for a copy-and-edit
deployment.

## License

MIT
