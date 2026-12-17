# AMA Architecture

## Overview

AMA runs as a single Docker container, driven by one daemon process. The
container image bundles every external tool the pipeline needs — including
tesseract and mkvtoolnix — so disc detection, identification, ripping,
analysis, and subtitle OCR all run in-process with no host-side component.

```
┌─────────────────────────────────────────────┐
│ Docker Container                            │
│                                             │
│  udev/poll → detect → identify → rip       │
│                ↓                            │
│           manifest.json                     │
│           subtitle analysis + OCR           │
│           web UI (port 8080)                │
└─────────────────────────────────────────────┘
```

## Repository Structure

```
ama/
  cmd/
    ama/
      main.go              # entry point, wires everything together
  internal/
    disc/
      detect.go            # /dev/sr* polling, disc insertion events
      type.go              # disc type detection (BD vs CD)
      label.go             # UDF volume label reader
    bluray/
      makemkv.go           # makemkvcon CLI wrapper
      bdmv.go              # BDMV/META/DL XML reader
      titles.go            # title selection logic
    cd/
      whipper.go           # whipper CLI wrapper + output parser
    identify/
      tmdb.go              # TMDB API client
      fuzzy.go             # disc label → title candidate ranking
    subtitle/
      analyze.go           # ffprobe wrapper, PGS detection, forced heuristic
      ocr.go               # pgsrip subprocess wrapper, PGS → SRT conversion
    manifest/
      schema.go            # manifest types
      writer.go            # atomic JSON writes
    radarr/
      client.go            # Radarr + Sonarr API clients
    web/
      server.go            # HTTP server (html/template + HTMX)
      handlers.go          # route handlers
      templates/
        layout.html
        queue.html          # disc queue + rip status
        confirm.html        # ID confirmation + manifest preview
        history.html        # completed rips
  config/
    config.go              # config struct + YAML loading
  Dockerfile               # container image: ama binary + makemkv, whipper,
                            # ffmpeg, mkvtoolnix, tesseract
  .github/
    workflows/
      ci.yml               # lint + vet + build + test
  Makefile
  go.mod
  README.md
  LICENSE
```

## Rip Flow

### Blu-ray

```
1. Disc inserted → /dev/sr0 detected
2. disc/type.go: confirm BD (not CD/DVD)
3. bluray/bdmv.go: read BDMV/META/DL/*.xml
   → disc title, year (if present)
   → no title: fall back to the UDF volume label (disc/label.go)
4. identify/tmdb.go: search TMDB
   → ranked candidates (title, year, poster, TMDB ID)
   → runtime for each of the top 3 (/movie/{id})
   → bluray/makemkv.go: read title info, and bluray/titles.go: classify
     tracks (both reused for the rip), so the main feature's duration is
     on the manifest for comparison before confirmation
5. web/confirm.html: present top 3 to user
   → user selects or searches manually
   → confirmed TMDB ID written to manifest
6. bluray/makemkv.go: rip all titles above minimum duration
   → first, free space is checked on output.temp and output.movies
     (those titles' sizes from title info, plus the feature's again for
     *.processed.mkv, plus 1 GB headroom); too little stops before ripping
     with an error
   → a title whose duration no longer matches the title info (disc
     swapped after insertion) stops the rip with an error
7. track classification from step 4 applied:
   → longest track = main feature
   → tracks within 10% of main = alternate cuts (flag for review)
   → tracks with commentary audio = flagged
   → remaining = extras candidates
8. subtitle/analyze.go: analyze all subtitle streams
   → detect PGS tracks
   → detect forced candidates (eng, size ratio < 0.25)
   → write *.subtitles.json
9. subtitle/ocr.go: for each PGS track
   → PGS → SRT via pgsrip/tesseract
   → mkvmerge: produce *.processed.mkv (original preserved)
   → update manifest: subtitles[n].converted = true
10. manifest/writer.go: write complete manifest JSON
11. radarr/client.go: add movie by TMDB ID + trigger import scan
12. eject disc
```

### CD

```
1. Disc inserted → /dev/sr0 detected
2. disc/type.go: confirm CD
3. cd/whipper.go: read disc TOC → MusicBrainz lookup (whipper-native)
4. exactly one MB release for the disc ID → auto-confirmed
   otherwise web/confirm.html: present MB candidates
   → user confirms album/artist/year
5. cd/whipper.go: rip with AccurateRip verification
   → first, output.music must have 1 GB free, or the rip stops with an
     error
   → FLAC output per track
   → embedded MusicBrainz metadata
6. manifest/writer.go: write manifest
7. eject disc
```

## Title Selection Logic

Title selection is the most failure-prone part of any automated ripping
pipeline. AMA applies the following rules in order:

1. **Tracks with a secondary audio track flagged as commentary** → excluded
   from main feature candidacy entirely, placed in `extras/`. This check is
   authoritative and runs first: a commentary-flagged track is a commentary
   regardless of its duration, even one within 10% of the feature or below
   the minimum duration below.
2. **Longest remaining track** → main feature
3. **Tracks within 10% of main feature duration** → flagged as alternate cuts,
   moved to `{edition-...}` naming, require manual confirmation in web UI
4. **Remaining tracks above minimum duration** (configurable, default 60s) →
   extras candidates, placed in `extras/` subfolder for manual classification

If every track on the disc is commentary-flagged, there is no clean track to
prefer, so the longest track is still the feature.

The web UI surfaces any ambiguous classification decisions before the rip is
considered complete.

## Subtitle Processing

### Analysis (analyze.go)

- Runs immediately post-rip on all MKV outputs
- Uses `ffprobe` to enumerate subtitle streams
- Records: stream index, codec, language, size, disposition flags
- Detects forced candidates: English PGS pairs where smaller track is
  < 25% the size of the larger
- Writes `{movie}.subtitles.json` alongside the MKV

### OCR (ocr.go)

- Runs in the same process immediately after analysis
- For each PGS track: extracts `.sup` via ffmpeg, OCRs via pgsrip/tesseract
- Sets forced + default flags on confirmed forced candidates
- Muxes converted SRT tracks into `{movie}.processed.mkv` (original preserved)
- Updates manifest: `subtitles[n].converted = true`

## Web UI

Four views, plus a debug bundle download, served via Go `html/template` + HTMX for live updates:

| View | Path | Purpose |
|------|------|---------|
| Queue | `/` | Active and pending discs, progress indicators |
| Confirm | `/confirm/:id` | TMDB/MB candidate selection, manifest preview |
| History | `/history` | Completed rips, with warnings/errors inline |
| Rip detail | `/history/:id` | One rip's metadata, full log, and raw manifest |
| Debug bundle | `/history/:id/debug.tgz` | Gzipped tar of the rip's `manifest.json`, `rip.txt` and `subtitles.json` (whichever exist), for sending when a rip goes wrong |

Each rip's log is written beside its manifest as `{base}.rip.txt` (the
daemon's log records, teed while that rip is in flight). Not `.log`: released
whipper refuses to rip into a directory holding any `*.log`.

No JavaScript framework. HTMX polls `/api/queue` for queue/progress updates.

## Manifest

See [MANIFEST.md](MANIFEST.md) for the full schema.

## Configuration

See [CONFIG.md](CONFIG.md) for the full configuration reference.
