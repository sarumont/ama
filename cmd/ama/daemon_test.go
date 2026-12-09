package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sarumont/ama/internal/disc"
	"github.com/sarumont/ama/internal/manifest"
)

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestRelocate(t *testing.T) {
	root := t.TempDir()

	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	oldPath := manifest.Path(root, m)
	if err := manifest.Write(oldPath, m); err != nil {
		t.Fatalf("writing initial manifest: %v", err)
	}

	// Confirmation sets the fields Dir/Path key on.
	m.Identification.Title = "Iron Man 3"
	m.Identification.Year = 2013

	newPath, err := relocate(root, m, oldPath)
	if err != nil {
		t.Fatalf("relocate: %v", err)
	}
	wantPath := filepath.Join(root, "Iron Man 3 (2013)", "Iron Man 3 (2013).manifest.json")
	if newPath != wantPath {
		t.Errorf("newPath = %q, want %q", newPath, wantPath)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Errorf("manifest missing at new path: %v", err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("old manifest still exists at %q: %v", oldPath, err)
	}
	if _, err := os.Stat(filepath.Dir(oldPath)); !os.IsNotExist(err) {
		t.Errorf("old (now-empty) directory still exists: %v", err)
	}
}

func TestRelocateRefusesToOverwriteExistingRip(t *testing.T) {
	root := t.TempDir()

	// A prior, already-completed rip already occupies the canonical path.
	existing := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	existing.Identification.Title = "Iron Man 3"
	existing.Identification.Year = 2013
	canonicalPath := manifest.Path(root, existing)
	if err := manifest.Write(canonicalPath, existing); err != nil {
		t.Fatalf("writing existing manifest: %v", err)
	}

	// A re-rip of the same movie starts at its own pre-confirmation path.
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	oldPath := manifest.Path(root, m)
	if err := manifest.Write(oldPath, m); err != nil {
		t.Fatalf("writing initial manifest: %v", err)
	}
	m.Identification.Title = "Iron Man 3"
	m.Identification.Year = 2013

	gotPath, err := relocate(root, m, oldPath)
	if err == nil {
		t.Fatal("relocate: want an error when the canonical path already exists, got nil")
	}
	if gotPath != oldPath {
		t.Errorf("relocate() path = %q, want unchanged %q so the caller can still record the error", gotPath, oldPath)
	}

	// The prior rip's manifest must be untouched.
	got, rerr := manifest.Read(canonicalPath)
	if rerr != nil {
		t.Fatalf("reading existing manifest: %v", rerr)
	}
	if got.ID != existing.ID {
		t.Errorf("existing manifest at canonical path was overwritten: id = %q, want %q", got.ID, existing.ID)
	}

	// The re-rip's own manifest must still be readable at oldPath.
	if _, rerr := manifest.Read(oldPath); rerr != nil {
		t.Errorf("re-rip's manifest at oldPath is gone: %v", rerr)
	}
}

func TestRelocateExistingByStatus(t *testing.T) {
	tests := []struct {
		status      manifest.Status
		wantReplace bool
	}{
		{manifest.StatusError, true},
		{manifest.StatusCanceled, true},
		{manifest.StatusComplete, false},
		{manifest.StatusRipping, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			root := t.TempDir()

			existing := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
			existing.Identification.Title = "Iron Man 3"
			existing.Identification.Year = 2013
			existing.Status = tt.status
			canonicalPath := manifest.Path(root, existing)
			if err := manifest.Write(canonicalPath, existing); err != nil {
				t.Fatalf("writing existing manifest: %v", err)
			}

			m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
			oldPath := manifest.Path(root, m)
			if err := manifest.Write(oldPath, m); err != nil {
				t.Fatalf("writing initial manifest: %v", err)
			}
			m.Identification.Title = "Iron Man 3"
			m.Identification.Year = 2013

			gotPath, err := relocate(root, m, oldPath)
			got, rerr := manifest.Read(canonicalPath)
			if rerr != nil {
				t.Fatalf("reading canonical manifest: %v", rerr)
			}
			if tt.wantReplace {
				if err != nil {
					t.Fatalf("relocate: %v", err)
				}
				if gotPath != canonicalPath {
					t.Errorf("relocate() path = %q, want %q", gotPath, canonicalPath)
				}
				if got.ID != m.ID {
					t.Errorf("canonical manifest id = %q, want the retry's %q", got.ID, m.ID)
				}
				return
			}
			if err == nil {
				t.Fatal("relocate: want an error, got nil")
			}
			if gotPath != oldPath {
				t.Errorf("relocate() path = %q, want unchanged %q", gotPath, oldPath)
			}
			if got.ID != existing.ID {
				t.Errorf("existing manifest was overwritten: id = %q, want %q", got.ID, existing.ID)
			}
		})
	}
}

// TestReplaceRip: the existing rip's media goes, subdirectories included;
// its manifest and log, and an earlier replacement's, are kept (#77).
func TestReplaceRip(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	m.Identification.Title, m.Identification.Year = "Iron Man 3", 2013
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	earlier := filepath.Join(dir, "Iron Man 3 (2013).manifest.json.replaced-20250101T000000Z")
	extra := filepath.Join(dir, "extras", "Trailer.mkv")
	// Not an audit file, despite its name.
	lookalike := filepath.Join(dir, "Feature.replaced-copy.mkv")
	for _, p := range []string{manifest.LogPath(path), earlier, extra, lookalike, filepath.Join(dir, "Iron Man 3 (2013).mkv")} {
		writeFile(t, p)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if err := replaceRip(root, m, now, root); err != nil {
		t.Fatalf("replaceRip: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{
		"Iron Man 3 (2013).manifest.json.replaced-20250101T000000Z",
		"Iron Man 3 (2013).manifest.json.replaced-20261209T120000Z",
		"Iron Man 3 (2013).rip.txt.replaced-20261209T120000Z",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("left in the rip dir:\n got  %q\n want %q", got, want)
	}
}

// TestReplaceRipRefuses: like the web UI's Delete rip, replaceRip deletes
// nothing in a directory that holds another rip's manifest at any depth,
// resolves outside the root, or contains another output root (#77).
func TestReplaceRipRefuses(t *testing.T) {
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	m.Identification.Title, m.Identification.Year = "Iron Man 3", 2013
	tests := []struct {
		name string
		// setup prepares root and returns the rip dir's real path and any
		// further output roots.
		setup func(t *testing.T, root string) (dir string, roots []string)
	}{
		{"nested manifest", func(t *testing.T, root string) (string, []string) {
			dir := manifest.Dir(root, m)
			writeFile(t, filepath.Join(dir, "extras", "Other.manifest.json"))
			return dir, nil
		}},
		{"symlink outside the root", func(t *testing.T, root string) (string, []string) {
			outside := t.TempDir()
			if err := os.Symlink(outside, manifest.Dir(root, m)); err != nil {
				t.Fatal(err)
			}
			return outside, nil
		}},
		{"contains another output root", func(t *testing.T, root string) (string, []string) {
			dir := manifest.Dir(root, m)
			music := filepath.Join(dir, "music")
			writeFile(t, filepath.Join(music, "Album", "Album.flac"))
			return dir, []string{music}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dir, roots := tt.setup(t, root)
			path := filepath.Join(dir, filepath.Base(manifest.Path(root, m)))
			if err := manifest.Write(path, m); err != nil {
				t.Fatal(err)
			}
			media := filepath.Join(dir, "Iron Man 3 (2013).mkv")
			writeFile(t, media)
			if err := replaceRip(root, m, time.Now(), roots...); err == nil {
				t.Fatal("replaceRip: want an error, got nil")
			}
			for _, p := range []string{path, media} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("%s: %v", p, err)
				}
			}
		})
	}
}

func writeFile(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRelocateNoOpWhenPathUnchanged(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeCD, "/dev/sr0")
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	// No identifying fields changed, so Dir/Path resolve the same way.
	got, err := relocate(root, m, path)
	if err != nil {
		t.Fatalf("relocate: %v", err)
	}
	if got != path {
		t.Errorf("relocate() = %q, want unchanged %q", got, path)
	}
}

func TestWaitForConfirmation(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	d := &daemon{log: newTestLogger()}

	confirmed := make(chan struct{})
	go func() {
		<-time.After(20 * time.Millisecond)
		_ = manifest.Update(path, func(mm *manifest.Manifest) error {
			mm.Identification.Confirmed = true
			return nil
		})
		close(confirmed)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	got, err := d.waitForConfirmation(ctx, path)
	<-confirmed
	if err != nil {
		t.Fatalf("waitForConfirmation: %v", err)
	}
	if !got.Identification.Confirmed {
		t.Error("returned manifest is not confirmed")
	}
}

func TestWaitForConfirmationCancelled(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	d := &daemon{log: newTestLogger()}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := d.waitForConfirmation(ctx, path); err == nil {
		t.Error("waitForConfirmation with a cancelled context: want an error, got nil")
	}
}

func TestRecordErrorAndWarning(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeCD, "/dev/sr0")
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	log := newTestLogger()

	recordWarning(path, log, "something odd but survivable")
	got, err := manifest.Read(path)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if len(got.Warnings) != 1 || got.Warnings[0] != "something odd but survivable" {
		t.Errorf("warnings = %v, want [\"something odd but survivable\"]", got.Warnings)
	}
	if got.Status == manifest.StatusError {
		t.Error("a warning must not flip status to error")
	}

	recordError(path, log, "ripping failed", os.ErrClosed)
	got, err = manifest.Read(path)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if len(got.Errors) != 1 {
		t.Fatalf("errors = %v, want exactly one", got.Errors)
	}
	if got.Status != manifest.StatusError {
		t.Errorf("status = %q, want %q", got.Status, manifest.StatusError)
	}
}

func TestFinishDoesNotOverwriteError(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeCD, "/dev/sr0")
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	log := newTestLogger()
	recordError(path, log, "ripping failed", os.ErrClosed)

	d := &daemon{log: log}
	d.finish(path)

	got, err := manifest.Read(path)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if got.Status != manifest.StatusError {
		t.Errorf("status = %q, want finish() to leave an errored manifest alone", got.Status)
	}
}

func TestFinishMarksComplete(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeCD, "/dev/sr0")
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	d := &daemon{log: newTestLogger()}
	d.finish(path)

	got, err := manifest.Read(path)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if got.Status != manifest.StatusComplete {
		t.Errorf("status = %q, want %q", got.Status, manifest.StatusComplete)
	}
	if got.RippedAt.IsZero() {
		t.Error("ripped_at was not set")
	}
}

// The detector can lose a disc (stale polls) and announce the next one with
// no removal in between. waitForConfirmation must give up on the pending
// disc and leave that insertion for runPipeline rather than drop it.
func TestWaitForConfirmationReinsertedWithoutRemoval(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var drive fakeDrive
	drive.set(disc.StatusDiscOK)
	d := &daemon{log: newTestLogger(), detector: disc.New("/dev/sr0", time.Second, &drive, 0)}
	detectorDone := make(chan struct{})
	go func() { defer close(detectorDone); d.detector.Run(ctx) }()
	defer func() { cancel(); <-detectorDone }()
	<-d.detector.Events() // the insertion runPipeline handled

	errc := make(chan error, 1)
	go func() { _, err := d.waitForConfirmation(ctx, path); errc <- err }()

	// Three no-info polls drop the disc without a DiscRemoved.
	drive.set(disc.StatusNoInfo)
	for start := drive.polls.Load(); drive.polls.Load() < start+4; {
		time.Sleep(50 * time.Millisecond)
	}
	drive.set(disc.StatusDiscOK)

	select {
	case err := <-errc:
		if !errors.Is(err, errDiscLost) {
			t.Fatalf("waitForConfirmation = %v, want errDiscLost", err)
		}
	case <-ctx.Done():
		t.Fatal("waitForConfirmation did not return")
	}
	if d.replay == nil || d.replay.Type != disc.DiscInserted {
		t.Errorf("replay = %+v, want the DiscInserted left for runPipeline", d.replay)
	}
}

// TestRetryGate covers which errored rips can be retried (#91) and that
// handleRetry drops a retry whose manifest changed after it was queued.
func TestRetryGate(t *testing.T) {
	root := t.TempDir()
	errored := manifest.New(manifest.DiscTypeBluRay, "/dev/null/sr0")
	errored.Status = manifest.StatusError
	path := manifest.Path(root, errored)
	if err := manifest.Write(path, errored); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	complete := *errored
	complete.Status = manifest.StatusComplete

	d := &daemon{log: newTestLogger(), disc: new(sync.Mutex), retry: make(chan retryOf, 1)}

	if got := d.RetryBlocked(&complete); !strings.Contains(got, "Only a failed rip") {
		t.Errorf("complete rip: RetryBlocked = %q", got)
	}
	canceled := *errored
	canceled.Status = manifest.StatusCanceled
	if got := d.RetryBlocked(&canceled); !strings.Contains(got, "Only a failed rip") {
		t.Errorf("canceled rip: RetryBlocked = %q", got)
	}
	if got := d.RetryBlocked(errored); !strings.Contains(got, "no longer in the drive") {
		t.Errorf("disc not in drive: RetryBlocked = %q", got)
	}

	d.setDriveRip(errored.ID)
	d.disc.Lock()
	if got := d.RetryBlocked(errored); !strings.Contains(got, "being processed") {
		t.Errorf("disc busy: RetryBlocked = %q", got)
	}
	d.disc.Unlock()
	if got := d.RetryBlocked(errored); got != "" {
		t.Fatalf("retryable rip: RetryBlocked = %q, want \"\"", got)
	}
	if err := d.Retry(errored, path); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if err := d.Retry(errored, path); err == nil {
		t.Error("second Retry while one is queued: want error, got nil")
	}

	// The manifest completes (say, a delete and re-rip) before the pipeline
	// picks the retry up: it is dropped, so handleDisc never runs (it would
	// clear driveRip once it found no disc).
	r := <-d.retry
	if err := manifest.Write(path, &complete); err != nil {
		t.Fatalf("rewriting manifest: %v", err)
	}
	d.handleRetry(context.Background(), r)
	if !d.inDrive(errored.ID) {
		t.Error("handleRetry ran a retry for a manifest that is no longer errored")
	}

	d.handleEvent(context.Background(), disc.Event{Type: disc.DiscRemoved, Device: "/dev/null/sr0"})
	if d.inDrive(errored.ID) {
		t.Error("DiscRemoved did not clear the drive's rip")
	}
}
