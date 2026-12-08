package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/bluray"
	"github.com/sarumont/ama/internal/cd"
	"github.com/sarumont/ama/internal/identify"
	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/musicbrainz"
	"github.com/sarumont/ama/internal/subtitle"
)

func TestOutputFileName(t *testing.T) {
	tests := []struct {
		name  string
		index int
		cls   bluray.Classification
		want  string
	}{
		{
			name: "feature",
			cls:  bluray.Classification{Role: bluray.RoleFeature},
			want: "Iron Man 3 (2013).mkv",
		},
		{
			name: "alternate cut carries the edition name",
			cls:  bluray.Classification{Role: bluray.RoleAlternateCut, Edition: "Alternate Cut 1"},
			want: "Iron Man 3 (2013) {edition-Alternate Cut 1}.mkv",
		},
		{
			name:  "extra goes under extras/ named by makemkv index",
			index: 2,
			cls:   bluray.Classification{Role: bluray.RoleExtra},
			want:  filepath.Join("extras", "Iron Man 3 (2013)_t02.mkv"),
		},
		{
			name:  "commentary also goes under extras/",
			index: 11,
			cls:   bluray.Classification{Role: bluray.RoleCommentary},
			want:  filepath.Join("extras", "Iron Man 3 (2013)_t11.mkv"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := outputFileName("Iron Man 3 (2013)", tt.index, tt.cls); got != tt.want {
				t.Errorf("outputFileName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRipToSourceIndex(t *testing.T) {
	// Mirrors the MakeMKV forum's own example of --minlength's compaction:
	// with a threshold that excludes everything but titles 5 and 12, title
	// #5 becomes rip index 0 and title #12 becomes rip index 1.
	allTracks := []bluray.Track{
		{Index: 0, DurationSeconds: 45},   // menu loop, below threshold
		{Index: 1, DurationSeconds: 30},   // transition, below threshold
		{Index: 5, DurationSeconds: 200},  // survives
		{Index: 9, DurationSeconds: 50},   // below threshold
		{Index: 12, DurationSeconds: 300}, // survives
	}

	got := ripToSourceIndex(allTracks, 60)
	want := map[int]int{0: 5, 1: 12}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ripToSourceIndex() = %v, want %v", got, want)
	}
}

func TestRipToSourceIndexNoFiltering(t *testing.T) {
	// minTrackDuration of 0 filters nothing, so rip indices equal source
	// indices one-to-one, matching Rip()'s own args logic (MinLengthSeconds
	// >= 0 still passes --minlength=0 to makemkvcon).
	allTracks := []bluray.Track{
		{Index: 0, DurationSeconds: 45},
		{Index: 1, DurationSeconds: 7200},
	}

	got := ripToSourceIndex(allTracks, 0)
	want := map[int]int{0: 0, 1: 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ripToSourceIndex() = %v, want %v", got, want)
	}
}

func TestRelativeToRoot(t *testing.T) {
	tests := []struct {
		name string
		root string
		path string
		want string
	}{
		{
			name: "path under root",
			root: "/media/library/music",
			path: "/media/library/music/Artist/Album/01 - Track.flac",
			want: filepath.Join("Artist", "Album", "01 - Track.flac"),
		},
		{
			name: "path not under root falls back to base name",
			root: "/media/library/music",
			path: "/tmp/somewhere/else/01 - Track.flac",
			want: "01 - Track.flac",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := relativeToRoot(tt.root, tt.path); got != tt.want {
				t.Errorf("relativeToRoot(%q, %q) = %q, want %q", tt.root, tt.path, got, tt.want)
			}
		})
	}
}

func TestMoveFile(t *testing.T) {
	t.Run("same filesystem rename", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.mkv")
		dst := filepath.Join(dir, "dst.mkv")
		if err := os.WriteFile(src, []byte("data"), 0o644); err != nil {
			t.Fatalf("writing src: %v", err)
		}
		if err := moveFile(src, dst); err != nil {
			t.Fatalf("moveFile: %v", err)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Errorf("source still exists after move: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != "data" {
			t.Errorf("dst content = %q, %v, want %q, nil", got, err, "data")
		}
	})

	t.Run("missing source is an error", func(t *testing.T) {
		dir := t.TempDir()
		if err := moveFile(filepath.Join(dir, "absent"), filepath.Join(dir, "dst")); err == nil {
			t.Error("moveFile with a missing source: want an error, got nil")
		}
	})
}

func TestRemoveOrphanedStaging(t *testing.T) {
	temp := t.TempDir()
	orphan := filepath.Join(temp, manifest.New(manifest.DiscTypeBluRay, "/dev/sr0").ID)
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "title_t00.mkv"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Not staging dirs: subtitle scratch files and anything else sharing output.temp.
	keep := []string{
		filepath.Join(temp, "other"),
		filepath.Join(temp, "0123abcd-0000-4000-8000-000000000000.bak"),
		filepath.Join(temp, "0123abcd-0000-4000-8000-000000000001.srt"),
	}
	for _, p := range keep[:2] {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(keep[2], nil, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Output.Temp = temp
	d := &daemon{cfg: cfg, log: newTestLogger()}
	d.removeOrphanedStaging()

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("orphaned staging dir still exists: %v", err)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed: %v", p, err)
		}
	}

	// A missing output.temp (created on first rip) must not panic; there
	// is nothing to assert beyond returning.
	cfg.Output.Temp = filepath.Join(temp, "absent")
	d.removeOrphanedStaging()
}

func TestFindRelease(t *testing.T) {
	releases := []musicbrainz.Release{
		{MBReleaseID: "aaa", Artist: "Artist A"},
		{MBReleaseID: "bbb", Artist: "Artist B"},
	}

	if got, ok := findRelease(releases, "bbb"); !ok || got.Artist != "Artist B" {
		t.Errorf("findRelease(bbb) = %+v, %v, want Artist B, true", got, ok)
	}
	if _, ok := findRelease(releases, "ccc"); ok {
		t.Error("findRelease(ccc): want not found, got a match")
	}
	if _, ok := findRelease(releases, ""); ok {
		t.Error("findRelease(\"\"): want not found (unmatched manual entry), got a match")
	}
}

func TestTrackInfoFor(t *testing.T) {
	release := musicbrainz.Release{
		Tracks: []musicbrainz.Track{
			{Number: 1, Title: "Where I Need to Be", DurationSeconds: 207},
			{Number: 2, Title: "California (Cast Iron Soul)", DurationSeconds: 245},
		},
	}

	title, duration := trackInfoFor(release, 2)
	if title != "California (Cast Iron Soul)" || duration != 245 {
		t.Errorf("trackInfoFor(2) = %q, %d, want %q, 245", title, duration, "California (Cast Iron Soul)")
	}

	title, duration = trackInfoFor(release, 99)
	if title != "" || duration != 0 {
		t.Errorf("trackInfoFor(99) = %q, %d, want \"\", 0", title, duration)
	}
}

func TestCandidatesToManifest(t *testing.T) {
	ranked := []identify.RankedCandidate{
		{Candidate: identify.Candidate{TMDBID: 68721, Title: "Iron Man 3", OriginalTitle: "Iron Man Three", Year: 2013, ReleaseDate: "2013-04-18", Overview: "Tony.", PosterPath: "/im3.jpg"}, Score: 0.97},
		{Candidate: identify.Candidate{TMDBID: 1, Title: "No Poster"}, Score: 0.1},
	}
	runtimes := map[int]int{68721: 130} // no runtime for id 1: lookup failed or TMDB has none
	want := []manifest.Candidate{
		{TMDBID: 68721, Title: "Iron Man 3", OriginalTitle: "Iron Man Three", Overview: "Tony.", RuntimeMinutes: 130, Date: "2013-04-18", Year: 2013, CoverArtURL: "https://image.tmdb.org/t/p/w185/im3.jpg", Score: 0.97},
		{TMDBID: 1, Title: "No Poster", Score: 0.1},
	}
	if got := candidatesToManifest(ranked, runtimes); !reflect.DeepEqual(got, want) {
		t.Errorf("candidatesToManifest() = %+v, want %+v", got, want)
	}
}

func TestMBReleasesToManifest(t *testing.T) {
	releases := []musicbrainz.Release{
		{MBReleaseID: "aaa", MBReleaseGroupID: "bbb", Artist: "Jamestown Revival", Album: "Utah (US pressing) (Disc 2 of 2)", Year: 2016, Date: "2016-05-13", Country: "US", Status: "Official", Barcode: "123456789", Packaging: "Digipak", Format: "CD", MediaPosition: 2, TrackCount: 10, Label: "Label", CatalogNumber: "CAT1", CoverArtURL: "https://coverartarchive.org/release/aaa/front-250"},
	}
	want := []manifest.Candidate{
		{MBReleaseID: "aaa", MBReleaseGroupID: "bbb", Artist: "Jamestown Revival", Album: "Utah (US pressing) (Disc 2 of 2)", Year: 2016, Date: "2016-05-13", Country: "US", Status: "Official", Barcode: "123456789", Packaging: "Digipak", Format: "CD", MediaPosition: 2, TrackCount: 10, Label: "Label", CatalogNumber: "CAT1", CoverArtURL: "https://coverartarchive.org/release/aaa/front-250"},
	}
	if got := mbReleasesToManifest(releases); !reflect.DeepEqual(got, want) {
		t.Errorf("mbReleasesToManifest() = %+v, want %+v", got, want)
	}
}

func TestSubtitlesToManifest(t *testing.T) {
	reason := "size ratio 0.06 vs stream 12"
	streams := []subtitle.SubtitleStream{
		{
			StreamIndex:           7,
			Codec:                 "hdmv_pgs_subtitle",
			Language:              "eng",
			SizeBytes:             2100000,
			ForcedCandidate:       true,
			ForcedCandidateReason: &reason,
			NeedsOCR:              true,
			Converted:             true,
		},
	}
	want := []manifest.Subtitle{
		{
			StreamIndex:           7,
			Codec:                 "hdmv_pgs_subtitle",
			Language:              "eng",
			SizeBytes:             2100000,
			ForcedCandidate:       true,
			ForcedCandidateReason: &reason,
			NeedsOCR:              true,
			Converted:             true,
		},
	}
	got := subtitlesToManifest(streams)
	if len(got) != 1 || got[0].StreamIndex != want[0].StreamIndex || got[0].ForcedCandidate != want[0].ForcedCandidate ||
		got[0].ForcedCandidateReason == nil || *got[0].ForcedCandidateReason != *want[0].ForcedCandidateReason {
		t.Errorf("subtitlesToManifest() = %+v, want %+v", got, want)
	}
}

func TestApplyCDLookup(t *testing.T) {
	now := time.Date(2026, 12, 2, 21, 0, 0, 0, time.UTC)
	rel := func(id, artist, album string) musicbrainz.Release {
		return musicbrainz.Release{MBReleaseID: id, MBReleaseGroupID: "g-" + id, Artist: artist, Album: album, Year: 2014, CoverArtURL: "cover-" + id}
	}
	tests := []struct {
		name          string
		releases      []musicbrainz.Release
		userConfirmed bool
		wantStatus    manifest.Status
		wantConfirmed bool
		wantReleaseID string
	}{
		{"one match auto-confirms", []musicbrainz.Release{rel("r1", "Jamestown Revival", "Wandering Man")}, false, manifest.StatusRipping, true, "r1"},
		{"several matches wait", []musicbrainz.Release{rel("r1", "A", "B"), rel("r2", "A", "B")}, false, manifest.StatusPendingConfirmation, false, ""},
		{"no match waits", nil, false, manifest.StatusPendingConfirmation, false, ""},
		{"user already confirmed is kept", []musicbrainz.Release{rel("r1", "A", "B")}, true, manifest.StatusRipping, true, "mine"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := manifest.New(manifest.DiscTypeCD, "/dev/sr1")
			if tt.userConfirmed {
				m.Identification.Confirmed = true
				m.Identification.MBReleaseID = "mine"
				m.Status = manifest.StatusRipping // what handleConfirmSubmit leaves
			}
			applyCDLookup(m, &cd.LookupResult{DiscID: "disc-1", Releases: tt.releases}, now)

			if m.Disc.MBDiscID != "disc-1" {
				t.Errorf("MBDiscID = %q, want disc-1", m.Disc.MBDiscID)
			}
			if len(m.Identification.Candidates) != len(tt.releases) {
				t.Errorf("candidates = %d, want %d", len(m.Identification.Candidates), len(tt.releases))
			}
			if m.Status != tt.wantStatus || m.Identification.Confirmed != tt.wantConfirmed || m.Identification.MBReleaseID != tt.wantReleaseID {
				t.Errorf("status=%q confirmed=%v release=%q, want %q %v %q",
					m.Status, m.Identification.Confirmed, m.Identification.MBReleaseID, tt.wantStatus, tt.wantConfirmed, tt.wantReleaseID)
			}
			if tt.name == "one match auto-confirms" {
				id := m.Identification
				if id.ConfirmedBy != "auto" || id.ConfirmedAt == nil || !id.ConfirmedAt.Equal(now) ||
					id.Artist != "Jamestown Revival" || id.Album != "Wandering Man" || id.Year != 2014 || id.MBReleaseGroupID != "g-r1" || id.CoverArtURL != "cover-r1" {
					t.Errorf("auto-confirmed identification = %+v", id)
				}
			}
		})
	}
}

func TestRemovePartialCD(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Artist", "Album")
	manifestPath := filepath.Join(dir, "Album.manifest.json")
	keep := []string{manifestPath, manifest.LogPath(manifestPath)}
	drop := []string{filepath.Join(dir, "01. Artist - Track.flac"), filepath.Join(dir, "Artist - Album.cue")}
	for _, p := range append(keep, drop...) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := removePartialCD(manifestPath); err != nil {
		t.Fatalf("removePartialCD: %v", err)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed: %v", filepath.Base(p), err)
		}
	}
	for _, p := range drop {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still present (err %v)", filepath.Base(p), err)
		}
	}
}
