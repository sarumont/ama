# AMA Configuration Reference

AMA is configured via a YAML file. By default AMA looks for `ama.yaml` in the
working directory, or the path set by the `AMA_CONFIG` environment variable.

## Full Example

```yaml
# ama.yaml

makemkv:
  key: ""                          # MakeMKV license key (required for BD)
  min_track_duration: 60           # seconds; tracks shorter than this are skipped

tmdb:
  api_key: ""                      # TMDB API read access token, sent as a
                                    # bearer token (required)
  auto_confirm_threshold: null     # fuzzy-match confidence (0,1] at or above
                                    # which a candidate is auto-confirmed
                                    # without a manual step; unset or below
                                    # this floor always requires manual
                                    # confirmation in the web UI

output:
  movies: /media/library/movies    # root path for movie output
  music: /media/library/music      # root path for music output
  temp: /tmp/ama                   # temp dir for in-progress rips

radarr:
  enabled: true
  url: http://radarr:7878
  api_key: ""
  quality_profile_id: 0            # required when enabled; no safe default,
                                    # find it via Radarr's own API/UI

sonarr:
  enabled: false                   # v2
  url: http://sonarr:8989
  api_key: ""
  quality_profile_id: 0            # required when enabled
  language_profile_id: 0           # required when enabled (Sonarr v3 only;
                                    # ignored by v4, harmless to set either way)

web:
  port: 8080
  host: "0.0.0.0"

subtitle:
  forced_ratio_threshold: 0.25    # smaller/larger size ratio below which a
                                   # track is flagged as forced candidate
  ocr_languages:
    - eng                          # tesseract language codes

disc:
  device: /dev/sr0                 # optical drive device
  poll_interval: 5                 # seconds between disc presence checks
  eject_on_complete: true
```

## Environment Variable Overrides

All config values can be overridden via environment variables using the prefix
`AMA_` and a single underscore for nesting (a double underscore is also
accepted, for disambiguating a field name that itself contains an underscore
— e.g. `AMA_SUBTITLE__FORCED_RATIO_THRESHOLD`; if both forms are set for the
same field, the single-underscore form wins):

```
AMA_MAKEMKV_KEY=...
AMA_TMDB_API_KEY=...
AMA_RADARR_API_KEY=...
AMA_OUTPUT_MOVIES=/media/movies
AMA_WEB_PORT=9090
```

`AMA_MAKEMKV_ACCEPT_EULA=yes` looks like one of these but is not a config
value: it is read only by the container's `docker-entrypoint.sh` (see
[Docker Compose Example](#docker-compose-example)) and has no `ama.yaml`
equivalent.

## Docker Compose Example

CI publishes the full image, with MakeMKV, as **`ghcr.io/sarumont/ama`**
(tagged `latest` and the commit SHA) on every merge to `main` — see
`.github/workflows/docker.yml`. It is `ghcr.io/sarumont/ama-base` (whipper,
ffmpeg, mkvtoolnix, tesseract, pgsrip, the `ama` binary; `Dockerfile.base`)
plus MakeMKV layered on top by the top-level `Dockerfile`.

**MakeMKV EULA.** MakeMKV ships in the image unmodified, together with its
EULA, as the EULA's redistribution clause permits (see the `Dockerfile`
header). Using it is still your call: `makemkvcon` is only put on `PATH` when
you set `AMA_MAKEMKV_ACCEPT_EULA=yes`, after reading the EULA
(`/opt/makemkv/share/doc/makemkv/EULA` in the image, or
<https://www.makemkv.com/eula/>). Without it the container runs normally and
CD ripping works, but Blu-ray ripping is disabled (startup logs say so).

To build locally instead of pulling — e.g. to bundle extra Tesseract
languages — `docker build -t ama:latest .` pulls `ama-base` for its base
layer. To build everything from scratch without trusting the published base:

```
docker build -f Dockerfile.base -t ama-base:local .
docker build --build-arg AMA_BASE_IMAGE=ama-base:local -t ama:latest .
```

A ready-to-edit compose file lives at
[`docker-compose.example.yml`](../docker-compose.example.yml) in the repo
root. Copy it to `docker-compose.yml` (git-ignored), adjust the device, its
owning GID, library paths and `PUID`/`PGID` for your host, and put
`MAKEMKV_KEY` / `TMDB_API_KEY` in a `.env` file next to it.

The image's `HEALTHCHECK` curls `127.0.0.1:${AMA_WEB_PORT:-8080}` — it cannot
see a `web.port` set only in `ama.yaml`. If you change the listen port, set
`AMA_WEB_PORT` to match (as `docker-compose.example.yml` does) or the
healthcheck will report `unhealthy` even though the server is up.

The container starts as root and `docker-entrypoint.sh` remaps the image's
`ama` user to `PUID`/`PGID` (default 1000:1000, the image's baked-in user)
before dropping privileges via `gosu` — no uid/gid baked into the image at
build time can match every host: a root-owned NAS mount, a second local
account, and so on. Only `ama`'s own directories (`/home/ama`, `/config`) are
re-owned on every container start; `/media/library` and `/tmp/ama` are not
recursively `chown`ed, since that is normally a large volume and would slow
every start down. Set `PUID`/`PGID` to match whatever already owns the
library on the host instead of relying on AMA to fix it up.

Then `docker compose pull && docker compose up -d`.

### Build Arguments

**Top-level `Dockerfile`:**

| Arg | Default | Purpose |
|---|---|---|
| `AMA_BASE_IMAGE` | `ghcr.io/sarumont/ama-base:latest` | Base image the final image is layered on. Point at a locally built `ama-base:local` to build fully from scratch |
| `MAKEMKV_VERSION` | `2.0.0` | MakeMKV beta builds expire ~60 days after release — bump this and rebuild when `makemkvcon` reports an expired version |

**`Dockerfile.base` (only needed if building `ama-base` yourself):**

| Arg | Default | Purpose |
|---|---|---|
| `TESSERACT_LANGS` | `eng osd fra deu spa ita jpn` | Tesseract language packs bundled into the image |
| `PGSRIP_VERSION` | `0.1.12` | pgsrip release used for PGS → SRT |
| `WHIPPER_VERSION` | `0.10.0-5+b3` | Exact installable Debian *binary* package version of whipper (not just the source version — a binNMU rebuild can append `+bN`). Pinned rather than a bare `apt-get install whipper` for reproducibility and to match the whipper 0.10.0 output shape `internal/testutil/testdata/examples/whipper/` fixtures assume (#9) |

`subtitle.ocr_languages` may only name languages present in `TESSERACT_LANGS` —
the set is fixed at build time and AMA fails fast at startup on an unknown
language rather than installing packs at runtime. To add one, rebuild with the
extra [Debian `tesseract-ocr-<code>`](https://packages.debian.org/trixie/tesseract-ocr)
packs appended:

```
docker build -f Dockerfile.base \
             --build-arg TESSERACT_LANGS="eng osd fra deu spa ita jpn nld swe" \
             -t ama-base:local .
docker build --build-arg AMA_BASE_IMAGE=ama-base:local -t ama:latest .
```
