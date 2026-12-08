package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/bluray"
	"github.com/sarumont/ama/internal/cd"
	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/musicbrainz"
	"github.com/sarumont/ama/internal/testutil"
)

func TestCheckFreeSpace(t *testing.T) {
	const gb = 1_000_000_000
	// Two titles ripped (12 GB, so 13 GB staged with headroom), one under
	// --minlength; the 10 GB feature gets a processed copy.
	tracks := []bluray.Track{
		{Index: 0, DurationSeconds: 30, SizeBytes: 5 * gb},
		{Index: 1, DurationSeconds: 7000, SizeBytes: 10 * gb},
		{Index: 2, DurationSeconds: 600, SizeBytes: 2 * gb},
	}
	needs := blurayNeeds(tracks, 60, 10*gb, "/temp", "/movies")

	tests := []struct {
		name      string
		fs        map[string]fsSpace
		statErr   map[string]error
		wantOK    bool
		wantError string
		wantWarn  string
	}{
		{
			name:   "one filesystem, enough",
			fs:     map[string]fsSpace{"/temp": {Free: 23 * gb, Dev: 1}, "/movies": {Free: 23 * gb, Dev: 1}},
			wantOK: true,
		},
		{
			name:      "one filesystem, short",
			fs:        map[string]fsSpace{"/temp": {Free: 22 * gb, Dev: 1}, "/movies": {Free: 22 * gb, Dev: 1}},
			wantError: "checking free space: need ~23.0 GB on /temp and /movies, 22.0 GB free",
		},
		{
			name:   "separate filesystems, enough",
			fs:     map[string]fsSpace{"/temp": {Free: 13 * gb, Dev: 1}, "/movies": {Free: 23 * gb, Dev: 2}},
			wantOK: true,
		},
		{
			name:      "separate filesystems, temp short",
			fs:        map[string]fsSpace{"/temp": {Free: 12 * gb, Dev: 1}, "/movies": {Free: 100 * gb, Dev: 2}},
			wantError: "checking free space: need ~13.0 GB on /temp, 12.0 GB free",
		},
		{
			// The library receives the staged titles as well as the
			// processed copy.
			name:      "separate filesystems, library short",
			fs:        map[string]fsSpace{"/temp": {Free: 100 * gb, Dev: 1}, "/movies": {Free: 22 * gb, Dev: 2}},
			wantError: "checking free space: need ~23.0 GB on /movies, 22.0 GB free",
		},
		{
			name:     "unreadable free space does not block the rip",
			fs:       map[string]fsSpace{"/movies": {Free: 100 * gb, Dev: 2}},
			statErr:  map[string]error{"/temp": errors.New("statfs /temp: permission denied")},
			wantOK:   true,
			wantWarn: "checking free space: statfs /temp: permission denied",
		},
		{
			// The readable path is still checked.
			name:      "unreadable temp, library short",
			fs:        map[string]fsSpace{"/movies": {Free: 22 * gb, Dev: 2}},
			statErr:   map[string]error{"/temp": errors.New("statfs /temp: permission denied")},
			wantError: "checking free space: need ~23.0 GB on /movies, 22.0 GB free",
			wantWarn:  "checking free space: statfs /temp: permission denied",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "m.manifest.json")
			if err := manifest.Write(path, manifest.New(manifest.DiscTypeBluRay, testDevice)); err != nil {
				t.Fatal(err)
			}
			d := &daemon{cfg: config.Default(), log: newTestLogger(), statFS: func(p string) (fsSpace, error) {
				return tt.fs[p], tt.statErr[p]
			}}
			if got := d.checkFreeSpace(path, needs...); got != tt.wantOK {
				t.Errorf("checkFreeSpace = %v, want %v", got, tt.wantOK)
			}
			m, err := manifest.Read(path)
			if err != nil {
				t.Fatal(err)
			}
			var wantErrors, wantWarnings []string
			if tt.wantError != "" {
				wantErrors = []string{tt.wantError}
			}
			if tt.wantWarn != "" {
				wantWarnings = []string{tt.wantWarn}
			}
			checkMessages(t, "errors", m.Errors, wantErrors)
			checkMessages(t, "warnings", m.Warnings, wantWarnings)
		})
	}
}

// statFS falls back to the nearest existing ancestor: output.temp does not
// exist before the first rip.
func TestStatFSMissingDir(t *testing.T) {
	dir := t.TempDir()
	want, err := statFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := statFS(filepath.Join(dir, "not", "yet"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Dev != want.Dev || got.Free == 0 {
		t.Errorf("statFS(missing) = %+v, want dev %d and some free space", got, want.Dev)
	}
}

// TestRipCDNotEnoughFreeSpace: a confirmed CD rip with too little room in
// output.music stops with the needed and free amounts, without running
// whipper's rip (#114). Driven as a retry, whose identification is already
// confirmed.
func TestRipCDNotEnoughFreeSpace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	music := t.TempDir()

	info, err := os.ReadFile(filepath.Join("..", "..", "internal", "cd", "testdata", "whipper", "cd-info-match", "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	release, err := os.ReadFile(filepath.Join("..", "..", "internal", "musicbrainz", "testdata", "discid_match.json"))
	if err != nil {
		t.Fatal(err)
	}
	mbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(release)
	}))
	t.Cleanup(mbSrv.Close)
	runner := &testutil.FakeRunner{Responses: map[string][]byte{
		testutil.Key("whipper", "cd", "-d", testDevice, "info"): info,
	}}
	client := cd.NewClient(musicbrainz.New("ama-test", mbSrv.Client(), mbSrv.URL))
	client.Runner = runner

	prior := manifest.New(manifest.DiscTypeCD, testDevice)
	prior.Status = manifest.StatusError
	prior.Disc.MBDiscID = "T3STmatchD1scIDXXXXXXXXXXXX-"
	prior.Identification = manifest.Identification{
		Method: "musicbrainz", Artist: "Artist", Album: "Album",
		MBReleaseID: "22222222-2222-2222-2222-222222222222", Confirmed: true, ConfirmedBy: "user",
	}
	priorPath := manifest.Path(music, prior)
	if err := manifest.Write(priorPath, prior); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Output.Music = music
	cfg.Disc.EjectOnComplete = false
	var statted []string
	d := &daemon{cfg: cfg, log: newTestLogger(), cd: client, statFS: func(p string) (fsSpace, error) {
		statted = append(statted, p)
		return fsSpace{Free: 500_000_000}, nil
	}}
	d.ripCD(ctx, testDevice, &retryOf{m: prior, path: priorPath})

	paths, err := filepath.Glob(filepath.Join(music, "*", "*", "*.manifest.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("want one relocated manifest, got %v (err %v)", paths, err)
	}
	m, err := manifest.Read(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != manifest.StatusError {
		t.Errorf("status = %q, want %q", m.Status, manifest.StatusError)
	}
	checkMessages(t, "errors", m.Errors, []string{"checking free space: need ~1.0 GB on " + music + ", 0.5 GB free"})
	if len(statted) != 1 || statted[0] != music {
		t.Errorf("free space read on %q, want only %q", statted, music)
	}
	for _, c := range runner.Calls {
		if strings.Contains(c, " rip") {
			t.Errorf("ripped despite too little space: %s", c)
		}
	}
}
