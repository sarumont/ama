package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/bluray"
	"github.com/sarumont/ama/internal/cd"
	"github.com/sarumont/ama/internal/disc"
	"github.com/sarumont/ama/internal/identify"
	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/musicbrainz"
	"github.com/sarumont/ama/internal/testutil"
)

// TestRetryDoesNotOverwriteArchivedRip: a re-rip of an archived disc fails at
// relocate and leaves an errored, confirmed manifest in its {ID} directory.
// Retrying it must go through relocate again, not write straight over the
// archived rip's manifest (#91).
func TestRetryDoesNotOverwriteArchivedRip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	movies, temp := t.TempDir(), t.TempDir()

	archived := manifest.New(manifest.DiscTypeBluRay, testDevice)
	archived.Status = manifest.StatusComplete
	archived.Identification = manifest.Identification{Title: "Iron Man 3", Year: 2013, Confirmed: true, ConfirmedBy: "user"}
	archivedPath := manifest.Path(movies, archived)
	if err := manifest.Write(archivedPath, archived); err != nil {
		t.Fatal(err)
	}

	prior := manifest.New(manifest.DiscTypeBluRay, testDevice)
	prior.Status = manifest.StatusError
	label := "Iron Man 3"
	prior.Disc.Label = &label
	priorPath := manifest.Path(movies, prior) // {ID} dir: never relocated
	prior.Identification = archived.Identification
	if err := manifest.Write(priorPath, prior); err != nil {
		t.Fatal(err)
	}

	var calls, movieCalls atomic.Int32
	tmdbSrv := newTMDBServer(t, true, false, &calls, &movieCalls)
	cfg := config.Default()
	cfg.Output.Movies, cfg.Output.Temp = movies, temp
	cfg.Disc.EjectOnComplete = true
	log := newTestLogger()
	var ejects atomic.Int32
	d := &daemon{
		cfg: cfg,
		log: log,
		bluray: &bluray.Client{
			Runner: &fakeMakeMKV{
				fixtures: testutil.NewFixtureRunner(nonFatalTB{t}, filepath.Join("testdata", "bluray", "standard")),
				tempRoot: temp,
			},
			MinLengthSeconds: cfg.MakeMKV.MinTrackDuration,
			Log:              log,
		},
		tmdb:  identify.New("token", tmdbSrv.Client(), tmdbSrv.URL),
		eject: func(context.Context) error { ejects.Add(1); return nil },
	}

	mounted := disc.MountedDisc{Kind: disc.KindBluRay, Root: writeBDMV(t, label), Release: func() error { return nil }}
	d.ripDisc(ctx, testDevice, mounted, &retryOf{m: prior, path: priorPath})
	// Left in the drive for a Replace (#77).
	if n := ejects.Load(); n != 0 {
		t.Errorf("ejects = %d, want 0", n)
	}

	got, err := manifest.Read(archivedPath)
	if err != nil {
		t.Fatalf("reading archived manifest: %v", err)
	}
	if got.ID != archived.ID || got.Status != manifest.StatusComplete {
		t.Errorf("archived manifest = {id %s, status %s}, want untouched {id %s, complete}", got.ID, got.Status, archived.ID)
	}
	m, err := manifest.Read(priorPath)
	if err != nil {
		t.Fatalf("reading retried manifest: %v", err)
	}
	if m.Status != manifest.StatusError || len(m.Errors) == 0 || !strings.Contains(m.Errors[len(m.Errors)-1], "relocating manifest") {
		t.Errorf("retried manifest = {status %s, errors %q}, want the relocate refusal", m.Status, m.Errors)
	}
	if !d.Replaces(m) {
		t.Error("Replaces(errored rip) = false, want true: the archived rip is in its way")
	}
	if d.Replaces(got) {
		t.Error("Replaces(archived rip) = true, want false")
	}
}

// TestRipCDRetryRejectsOtherDisc: a CD retry finding a different disc ID in
// the drive records that on the errored manifest, which keeps its own disc ID
// and identification, and rips nothing (#91).
func TestRipCDRetryRejectsOtherDisc(t *testing.T) {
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
	prior.Disc.MBDiscID = "SomeOtherDiscID"
	prior.Identification = manifest.Identification{Method: "musicbrainz", Artist: "Artist", Album: "Album", MBReleaseID: "r1", Confirmed: true, ConfirmedBy: "user"}
	priorPath := manifest.Path(music, prior)
	if err := manifest.Write(priorPath, prior); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Output.Music = music
	d := &daemon{cfg: cfg, log: newTestLogger(), cd: client}
	if id := d.ripCD(ctx, testDevice, &retryOf{m: prior, path: priorPath}); id != "" {
		t.Errorf("ripCD returned id %q, want \"\"", id)
	}

	m, err := manifest.Read(priorPath)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if m.ID != prior.ID || m.Status != manifest.StatusError || m.Disc.MBDiscID != prior.Disc.MBDiscID || !m.Identification.Confirmed {
		t.Errorf("manifest = {id %s, status %s, disc id %s, confirmed %v}, want the errored rip's, kept", m.ID, m.Status, m.Disc.MBDiscID, m.Identification.Confirmed)
	}
	if len(m.Errors) == 0 || !strings.Contains(m.Errors[len(m.Errors)-1], "is not this rip's disc") {
		t.Errorf("errors = %q, want the disc mismatch", m.Errors)
	}
	for _, c := range runner.Calls {
		if strings.Contains(c, " rip") {
			t.Errorf("ripped despite the mismatch: %s", c)
		}
	}
}
