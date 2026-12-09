# AMA Manifest Schema

Every rip produces a JSON manifest written alongside the output files.
The manifest is the authoritative record of the rip and is used by downstream
tooling (subtitle OCR processor, Radarr integration, extras sorting workflow).

## Location

```
{output_path}/{Title} ({Year})/
  {Title} ({Year}).mkv              ← main feature
  {Title} ({Year}).subtitles.json   ← subtitle analysis
  {Title} ({Year}).processed.mkv    ← post-OCR output
  {Title} ({Year}).manifest.json    ← this file
  extras/
    ...
```

## Schema

```json
{
  "id": "550e8400-e29b-41d4-a716-446655440000",
  "ama_version": "0.1.0",
  "detected_at": "2026-08-19T14:20:00Z",
  "ripped_at": "2026-08-19T14:23:00Z",
  "status": "complete",

  "disc": {
    "type": "bluray",
    "label": "MARVELS_IRON_MAN_3_BLU_RAY",
    "device": "/dev/sr0",
    "feature_duration_seconds": 7647
  },

  "identification": {
    "method": "volume_label+tmdb",
    "tmdb_id": 68721,
    "imdb_id": "tt1300854",
    "title": "Iron Man 3",
    "year": 2013,
    "cover_art_url": "https://image.tmdb.org/t/p/w185/qhPtAc1TKbMPqNvcdXSOn9Bn7hZ.jpg",
    "confidence": 0.97,
    "confirmed": true,
    "confirmed_at": "2026-08-19T14:23:45Z",
    "confirmed_by": "user",
    "candidates": [
      { "tmdb_id": 68721, "title": "Iron Man 3", "original_title": "Iron Man 3", "overview": "When Tony Stark's world is torn apart by a formidable terrorist called the Mandarin, he starts an odyssey of rebuilding and retribution.", "runtime_minutes": 130, "date": "2013-04-18", "year": 2013, "cover_art_url": "https://image.tmdb.org/t/p/w185/qhPtAc1TKbMPqNvcdXSOn9Bn7hZ.jpg", "score": 0.97 },
      { "tmdb_id": 99861, "title": "Avengers: Age of Ultron", "original_title": "Avengers: Age of Ultron", "runtime_minutes": 141, "date": "2015-04-22", "year": 2015, "score": 0.12 }
    ]
  },

  "tracks": [
    {
      "makemkv_index": 0,
      "duration_seconds": 7647,
      "size_bytes": 28000000000,
      "audio_track_count": 2,
      "chapter_count": 25,
      "role": "feature",
      "role_reason": "longest track",
      "output_file": "Iron Man 3 (2013).mkv",
      "edition": null,
      "status": "ok",
      "error": null
    },
    {
      "makemkv_index": 2,
      "duration_seconds": 659,
      "size_bytes": 890000000,
      "audio_track_count": 1,
      "chapter_count": 1,
      "role": "extra",
      "role_reason": "duration below feature threshold",
      "output_file": "extras/Iron Man 3 (2013)_t02.mkv",
      "edition": null,
      "status": "ok",
      "error": null
    }
  ],

  "subtitles": [
    {
      "stream_index": 7,
      "codec": "hdmv_pgs_subtitle",
      "language": "eng",
      "size_bytes": 2100000,
      "forced_flag_in_source": false,
      "default_flag_in_source": false,
      "hearing_impaired": false,
      "forced_candidate": true,
      "forced_candidate_reason": "size ratio 0.06 vs stream 12 (2100000 vs 33000000 bytes)",
      "paired_with_stream_index": 12,
      "needs_ocr": true,
      "converted": true,
      "conversion_error": null
    },
    {
      "stream_index": 12,
      "codec": "hdmv_pgs_subtitle",
      "language": "eng",
      "size_bytes": 33000000,
      "forced_flag_in_source": false,
      "default_flag_in_source": false,
      "hearing_impaired": false,
      "forced_candidate": false,
      "forced_candidate_reason": null,
      "paired_with_stream_index": 7,
      "needs_ocr": true,
      "converted": true,
      "conversion_error": null
    }
  ],

  "output": {
    "path": "/media/library/movies/Iron Man 3 (2013)/",
    "main_feature": "Iron Man 3 (2013).mkv",
    "processed_feature": "Iron Man 3 (2013).processed.mkv"
  },

  "radarr": {
    "added": true,
    "added_at": "2026-08-19T14:31:00Z",
    "import_triggered": true,
    "import_triggered_at": "2026-08-19T14:31:05Z"
  },

  "sonarr": {
    "added": false,
    "added_at": null,
    "import_triggered": false,
    "import_triggered_at": null
  },

  "warnings": [],
  "errors": []
}
```

Blu-ray rips populate whichever of `radarr`/`sonarr` matches the content type;
the other is left in its zero state. CD rips omit both blocks entirely.

`cover_art_url` (on `identification` and on each candidate) is a thumbnail of
the match's artwork: a TMDB poster for a Blu-ray, a Cover Art Archive front
cover for a CD. It is omitted when there is none.

A Blu-ray candidate also carries TMDB's `original_title`, `overview`, release
`date` and `runtime_minutes` (omitted when TMDB has none or the lookup failed).
`disc.feature_duration_seconds` is the main feature's duration from MakeMKV's
title info, read before confirmation so the confirm page can show how each
candidate's runtime compares; it is omitted until known.

### Progress

While a rip runs, AMA records the rip tool's latest progress report in a
top-level `progress` object, shared by Blu-ray and CD manifests:

```json
"progress": {
  "operation": "Saving all titles to MKV files",
  "percent": 42.7,
  "updated_at": "2026-08-19T14:30:00Z"
}
```

It is omitted until the first report arrives, overwritten in place (at most
every 2 seconds, plus each operation's first 100% report) as the rip runs, and
left at its last value afterwards. It is advisory: only meaningful while
`status` is `ripping`.

## Status Values

| Status | Meaning |
|--------|---------|
| `identifying` | Reading the disc and looking up identification candidates |
| `pending_confirmation` | Waiting for user to confirm disc identification |
| `ripping` | MakeMKV/whipper in progress |
| `analyzing` | Subtitle analysis running |
| `pending_ocr` | PGS → SRT OCR conversion in progress |
| `complete` | All steps finished successfully |
| `error` | One or more errors; see `errors` array |
| `canceled` | Stopped before finishing (disc removed before confirmation, or canceled from the web UI); the reason is the last entry in `warnings` |

`complete`, `error` and `canceled` are terminal. A re-rip of the same disc
replaces an `error` or `canceled` rip at the same location, but never a
`complete` one.

## Role Values (tracks)

| Role | Meaning |
|------|---------|
| `feature` | Main feature — longest track |
| `alternate_cut` | Within 10% of feature duration — flagged for review |
| `commentary` | Secondary audio track identified as commentary |
| `extra` | Below feature threshold — placed in extras/ |

## Track Status Values (Blu-ray tracks)

| Status | Meaning |
|--------|---------|
| `ok` | Ripped; `error` is null |
| `failed` | MakeMKV failed to rip this title; `error` says why and `output_file` is empty |

A rip can finish with some titles failed. If the `feature` failed, the rip
is `error`. If only other titles failed, it is `complete`, with each failed
title listed in `warnings` as well as marked on its track. Manifests written
before this field existed have no `status`; treat that as `ok`.

## CD Manifest

```json
{
  "id": "...",
  "ama_version": "0.1.0",
  "detected_at": "...",
  "ripped_at": "...",
  "status": "complete",

  "disc": {
    "type": "cd",
    "label": null,
    "device": "/dev/sr0",
    "mb_disc_id": "B_19i3Ud_NZrqTpJbk_9de2u2R4-"
  },

  "identification": {
    "method": "musicbrainz",
    "mb_release_id": "...",
    "mb_release_group_id": "...",
    "artist": "Jamestown Revival",
    "album": "The Education of a Wandering Man",
    "cover_art_url": "https://coverartarchive.org/release/.../front-250",
    "year": 2014,
    "confirmed": true,
    "confirmed_at": "...",
    "candidates": [
      { "mb_release_id": "b3f0a4a1-4d05-4f2e-9c39-1f0d4a2f8c11", "mb_release_group_id": "6a1e9c2d-0f77-4a1b-8ef3-2b7c5d9e0a44", "artist": "Jamestown Revival", "album": "The Education of a Wandering Man (Early CD pressing)", "year": 2014, "date": "2014-06-10", "country": "US", "status": "Official", "barcode": "888750534922", "packaging": "Digipak", "format": "CD", "media_position": 1, "track_count": 12, "label": "Republic Records", "catalog_number": "88875053492", "cover_art_url": "https://coverartarchive.org/release/b3f0a4a1-4d05-4f2e-9c39-1f0d4a2f8c11/front-250", "score": 0 }
    ]
  },

  "tracks": [
    {
      "number": 1,
      "title": "Where I Need to Be",
      "duration_seconds": 207,
      "accurate_rip": true,
      "output_file": "01 - Where I Need to Be.flac"
    }
  ],

  "output": {
    "path": "/media/library/music/Jamestown Revival/The Education of a Wandering Man/"
  },

  "warnings": [],
  "errors": []
}
```
