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
  eject_on_complete: true          # eject once a rip finishes: complete,
                                   # error, or canceled (not on shutdown);
                                   # false keeps a failed disc in the
                                   # drive so the web UI can retry it;
                                   # a disc an existing rip blocks always
                                   # stays, for the web UI's Replace
  read_offsets:                    # per-drive sample read offset for CD rips,
    /dev/sr0: 6                    # keyed by device path (required for CD;
                                    # see "CD Drive Read Offset" below)
```

## CD Drive Read Offset

Every CD drive model reads audio a fixed number of samples early or late.
whipper needs that offset to produce bit-exact rips and meaningful
AccurateRip results, and refuses to rip without it. AMA passes it explicitly
from `disc.read_offsets`, keyed by device path — the key must match
`disc.device` exactly (`/dev/cdrom` and `/dev/sr0` are different keys). A CD
rip on a device with no entry fails (and startup logs a warning). There is no
environment-variable override — it is a map, so it lives in `ama.yaml`.

To find a drive's offset, put a popular, commercially pressed CD with at least
3 tracks in it (one likely to be in the AccurateRip database). AMA will start
identifying it; wait for that to finish (the rip itself will refuse without an
offset), then run, from the directory holding your compose file:

```
docker compose exec ama whipper offset find -d /dev/sr0
```

Everything `offset find` needs ships in the image (whipper's Debian package
depends on `python3-cdio`), so nothing has to be installed on the host. Rerun
it if the drive reports busy. Copy the number from
`Read offset of device is: N.` — whipper also saves it to its own config,
which AMA ignores. Alternatively, look your drive model up in AccurateRip's
published drive offset list. Then add it to `ama.yaml` and restart AMA
(`docker compose restart ama`); config is only read at startup:

```yaml
disc:
  read_offsets:
    /dev/sr0: 6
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

CI publishes the image — the `ama` binary plus MakeMKV, whipper, ffmpeg,
mkvtoolnix, tesseract and pgsrip — as **`ghcr.io/sarumont/ama`** on every
merge to `main`; see `Dockerfile` and `.github/workflows/docker.yml`. Each
merge is also a release: the version is computed from the Conventional
Commits since the last tag (`feat` → minor, anything else → patch, breaking →
major, or minor while 0.x), the commit is tagged `vX.Y.Z` with a GitHub
release, and the image is tagged `X.Y.Z`, `X.Y`, `latest` and the commit SHA.
Pin `X.Y.Z` (or `X.Y` for patch updates); `ama --version` reports the same
`X.Y.Z`.

**MakeMKV EULA.** MakeMKV ships in the image unmodified, together with its
EULA, as the EULA's redistribution clause permits (see the `Dockerfile`
header). Using it is still your call: `makemkvcon` is only put on `PATH` when
you set `AMA_MAKEMKV_ACCEPT_EULA=yes`, after reading the EULA
(`/opt/makemkv/share/doc/makemkv/EULA` in the image, or
<https://www.makemkv.com/eula/>). Without it the container runs normally and
CD ripping works, but Blu-ray ripping is disabled (startup logs say so).

More generally, AMA probes its external tools at startup. If any Blu-ray
tool (`makemkvcon`, `ffprobe`, `ffmpeg`, `pgsrip`, `mkvmerge`) or the CD tool
(`whipper`) is missing, that disc kind is disabled rather than the daemon
failing: the startup log and a web UI banner name the missing tool, and a
disc of that kind is recorded as an error in History and ejected (when
`disc.eject_on_complete` is set) instead of being ripped.

**MakeMKV license key.** Set `makemkv.key` (`AMA_MAKEMKV_KEY`) to a
purchased MakeMKV key. AMA deliberately does not fetch or rotate MakeMKV's
public beta key: if MakeMKV is giving you value, buy it. Without a valid key,
Blu-ray rips fail once MakeMKV's evaluation period runs out.

To build locally instead of pulling — e.g. to bundle extra Tesseract
languages — run `docker build -t ama:latest .` and set `image: ama:latest` in
your compose file.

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

| Arg | Default | Purpose |
|---|---|---|
| `AMA_VERSION` | *(empty)* | Version stamped into `ama --version` and manifests' `ama_version`; CI sets it to the release version. Empty builds report `0.0.0-dev` |
| `MAKEMKV_VERSION` | `2.0.0` | MakeMKV beta builds expire ~60 days after release — bump this and rebuild when `makemkvcon` reports an expired version |
| `TESSERACT_LANGS` | `eng osd fra deu spa ita jpn` | Tesseract language packs bundled into the image |
| `PGSRIP_VERSION` | `0.1.12` | pgsrip release used for PGS → SRT |
| `WHIPPER_VERSION` | `0.10.0-5+b3` | Exact installable Debian *binary* package version of whipper (not just the source version — a binNMU rebuild can append `+bN`). Pinned rather than a bare `apt-get install whipper` for reproducibility and to match the whipper 0.10.0 output shape `internal/testutil/testdata/examples/whipper/` fixtures assume (#9) |

`subtitle.ocr_languages` may only name languages present in `TESSERACT_LANGS` —
the set is fixed at build time and AMA fails fast at startup on an unknown
language rather than installing packs at runtime. To add one, rebuild with the
extra [Debian `tesseract-ocr-<code>`](https://packages.debian.org/trixie/tesseract-ocr)
packs appended:

```
docker build --build-arg TESSERACT_LANGS="eng osd fra deu spa ita jpn nld swe" \
             -t ama:latest .
```
