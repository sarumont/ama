package web

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/manifest"
)

// testdataMovies/testdataMusic point at the fixture manifest trees in
// testdata/. Each subdirectory of testdataMovies is one manifest, laid out
// exactly the way manifest.Dir would produce it, so pointing
// cfg.Output.Movies at a single subdirectory isolates one fixture for a
// test that needs exactly one "active" (non-complete, non-error) manifest.
const (
	testdataMovies = "testdata/movies"
	testdataMusic  = "testdata/music"
)

// newHandlerTestServer builds a server whose output roots are movies/music
// (either may be "" to leave that root unset, matching an empty
// config.Output field).
func newHandlerTestServer(t *testing.T, movies, music string) *Server {
	t.Helper()
	cfg := config.Default()
	cfg.Output.Movies = movies
	cfg.Output.Music = music

	srv, err := New(Options{
		Config: cfg,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv
}

func get(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// post issues a form-encoded POST, the same content type confirm.html's
// plain HTML forms send (no enctype override), so it exercises the
// handlers the same way the browser would.
func post(t *testing.T, srv *Server, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// copyFixtureDir copies a testdata fixture directory into a fresh t.TempDir()
// and returns the copy's root. The write endpoints mutate the manifest at
// its on-disk path via manifest.Update, so any test that POSTs to one must
// run against a throwaway copy rather than testdata/ itself — otherwise the
// test would permanently rewrite a checked-in fixture.
func copyFixtureDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copying fixture %s: %v", src, err)
	}
	return dst
}

// readManifest re-reads the manifest at id's path under root (found by
// walking, the same way loadManifests does) so a test can assert on what a
// write endpoint actually persisted, not just what it returned.
func readManifest(t *testing.T, root, id string) *manifest.Manifest {
	t.Helper()
	var found *manifest.Manifest
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".manifest.json") {
			return err
		}
		m, rerr := manifest.Read(p)
		if rerr != nil {
			return rerr
		}
		if m.ID == id {
			found = m
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reading manifest %s under %s: %v", id, root, err)
	}
	if found == nil {
		t.Fatalf("no manifest with id %q under %s", id, root)
	}
	return found
}

// inProgressID is the "In Progress (2026)" fixture's manifest id.
const inProgressID = "88888888-8888-8888-8888-888888888888"

// fixtureWithStatus copies the "In Progress (2026)" fixture (a Blu-ray with
// tracks and subtitles) and sets its status, for the override endpoints,
// whose lock depends on status alone (overridesLocked).
func fixtureWithStatus(t *testing.T, status manifest.Status) string {
	t.Helper()
	root := copyFixtureDir(t, testdataMovies+"/In Progress (2026)")
	path := filepath.Join(root, "In Progress (2026).manifest.json")
	if err := manifest.SetStatus(path, status); err != nil {
		t.Fatalf("setting status: %v", err)
	}
	return root
}

// overridableFixture is fixtureWithStatus with a status overrides still
// apply to.
func overridableFixture(t *testing.T) string {
	t.Helper()
	return fixtureWithStatus(t, manifest.StatusPendingConfirmation)
}

func mustContain(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("body does not contain %q\ngot: %s", want, body)
	}
}

func mustNotContain(t *testing.T, body, want string) {
	t.Helper()
	if strings.Contains(body, want) {
		t.Errorf("body unexpectedly contains %q\ngot: %s", want, body)
	}
}

// --- GET / (queue) ---------------------------------------------------------

func TestHandleQueueEmpty(t *testing.T) {
	srv := newHandlerTestServer(t, t.TempDir(), t.TempDir())
	rec := get(t, srv, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	mustContain(t, rec.Body.String(), "No disc in the drive")
	// The empty state must still poll, or a newly inserted disc never shows.
	mustContain(t, rec.Body.String(), `hx-get="/api/queue"`)
}

func TestHandleQueueRipping(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies+"/Ripping Now (2026)", "")
	rec := get(t, srv, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	mustContain(t, body, "RIPPING_NOW")
	mustContain(t, body, "/dev/sr0")
	mustContain(t, body, "Ripping Now")
	mustContain(t, body, "badge-ripping")
	mustContain(t, body, "Saving all titles to MKV files — 42%")
	mustContain(t, body, `<progress max="100" value="42">`)
	// Polling must be wired for an in-progress rip.
	mustContain(t, body, `hx-get="/api/queue"`)
	mustContain(t, body, "every 3s")
}

func TestHandleQueuePendingConfirmationLinksToConfirm(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies+"/Pending Confirm (2026)", "")
	rec := get(t, srv, "/")
	body := rec.Body.String()
	mustContain(t, body, "badge-pending-confirmation")
	mustContain(t, body, `href="/confirm/44444444-4444-4444-4444-444444444444"`)
}

// --- GET /confirm/:id --------------------------------------------------------

func TestHandleConfirmUnknownID404s(t *testing.T) {
	srv := newHandlerTestServer(t, t.TempDir(), t.TempDir())
	rec := get(t, srv, "/confirm/does-not-exist")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	mustContain(t, rec.Body.String(), "Not Found")
}

func TestHandleConfirmBluray(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies, "")
	rec := get(t, srv, "/confirm/11111111-1111-1111-1111-111111111111")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	// Disc label + candidates, top candidate first.
	mustContain(t, body, "MARVELS_IRON_MAN_3_BLU_RAY")
	mustContain(t, body, "Iron Man 3")
	mustContain(t, body, "TMDB 68721")
	mustContain(t, body, "Avengers: Age of Ultron")

	// Tracks table: role, role_reason, output_file, and the alternate_cut
	// flag.
	mustContain(t, body, "Iron Man 3 (2013).mkv")
	mustContain(t, body, "longest track")
	mustContain(t, body, "alternate_cut")
	mustContain(t, body, "Needs review")
	mustContain(t, body, "row-flagged")

	// The confirm form itself still posts to #23's endpoint...
	mustContain(t, body, `hx-post="/confirm/11111111-1111-1111-1111-111111111111"`)
	// ...but this fixture is status complete, so #23's locking (see
	// isLocked in handlers.go) renders the role-override and forced-
	// subtitle controls as disabled text instead of hx-post forms.
	mustNotContain(t, body, `hx-post="/api/tracks/11111111-1111-1111-1111-111111111111/0/role"`)
	mustNotContain(t, body, `hx-post="/api/subtitles/11111111-1111-1111-1111-111111111111/7/forced"`)
	mustContain(t, body, "Locked — rip already started")

	// Subtitles table.
	mustContain(t, body, "hdmv_pgs_subtitle")
	mustContain(t, body, "size ratio 0.06")
}

func TestHandleConfirmCD(t *testing.T) {
	srv := newHandlerTestServer(t, "", testdataMusic)
	rec := get(t, srv, "/confirm/55555555-5555-5555-5555-555555555555")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	mustContain(t, body, "Jamestown Revival")
	mustContain(t, body, "The Education of a Wandering Man")
	mustContain(t, body, "/dev/sr0")
	mustNotContain(t, body, "MusicBrainz disc ID")
	mustNotContain(t, body, "Barcode")
	// CD candidates render MusicBrainz fields, not TMDB ones.
	mustContain(t, body, "release b3f0a4a1-4d05-4f2e-9c39-1f0d4a2f8c11")
	mustContain(t, body, "Utah")
	// CD track schema: number/title, not makemkv_index/role.
	mustContain(t, body, "Where I Need to Be")
	mustContain(t, body, "California (Cast Iron Soul)")
	// No subtitles section for a CD.
	mustNotContain(t, body, "Subtitles</h2>")
}

func TestHandleConfirmPendingCDShowsDiscAndReleaseDetails(t *testing.T) {
	srv := newHandlerTestServer(t, "", testdataMusic)
	rec := get(t, srv, "/confirm/77777777-7777-7777-7777-777777777777")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	mustContain(t, body, "/dev/sr0")
	mustContain(t, body, "MusicBrainz disc ID")
	mustContain(t, body, "T3STmatchD1scIDXXXXXXXXXXXX-")
	mustContain(t, body, "Pending Album (Early pressing) (Disc 2 of 2)")
	mustContain(t, body, "2020-06-01 · US · CD · 1 track · Official · Jewel Case · Pending Label (CAT-1) · Barcode 123456789")
	mustNotContain(t, body, " ·  · ")
	mustContain(t, body, `<img class="cover-candidate" src="https://coverartarchive.org/release/aaaa1111-1111-1111-1111-111111111111/front-250"`)
}

func TestHandleConfirmPendingSectionsShowPendingNotEmptyTable(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies+"/Pending Confirm (2026)", "")
	rec := get(t, srv, "/confirm/44444444-4444-4444-4444-444444444444")
	body := rec.Body.String()
	mustContain(t, body, "Ripping hasn't run yet")
	mustNotContain(t, body, "<table>")
}

// --- GET /history ------------------------------------------------------------

func TestHandleHistoryEmpty(t *testing.T) {
	srv := newHandlerTestServer(t, t.TempDir(), t.TempDir())
	rec := get(t, srv, "/history")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	mustContain(t, rec.Body.String(), "Nothing has been ripped yet")
}

func TestHandleHistoryListsCompletedAndErroredNewestFirst(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies, testdataMusic)
	rec := get(t, srv, "/history")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	// Only complete/error manifests appear — the active (ripping,
	// pending_confirmation) fixtures are excluded.
	mustContain(t, body, "Iron Man 3")
	mustContain(t, body, "Bad Disc")
	mustContain(t, body, "Jamestown Revival")
	mustNotContain(t, body, "Ripping Now")
	mustNotContain(t, body, "Pending Confirm")

	// Bad Disc errored before ripping started (ripped_at is zero), so it
	// sorts by detected_at (2026-09-01) ahead of the others.
	badDiscIdx := strings.Index(body, "Bad Disc")
	ironManIdx := strings.Index(body, "Iron Man 3")
	if badDiscIdx == -1 || ironManIdx == -1 || badDiscIdx > ironManIdx {
		t.Errorf("want Bad Disc (newer) before Iron Man 3 (older); body: %s", body)
	}

	// Error visual distinction + Radarr column.
	mustContain(t, body, "row-error")
	mustContain(t, body, "badge-error")
	mustContain(t, body, "added: yes")

	// A confirmed CD release shows its cover thumbnail, a Blu-ray its poster.
	mustContain(t, body, `<img class="cover-thumb" src="https://coverartarchive.org/release/b3f0a4a1-4d05-4f2e-9c39-1f0d4a2f8c11/front-250"`)
	mustContain(t, body, `<img class="cover-thumb" src="https://image.tmdb.org/t/p/w185/ironman3.jpg"`)

	// Each row links to its detail page; the raw manifest path is no longer
	// a column (it lives on the detail page).
	mustContain(t, body, `href="/history/11111111-1111-1111-1111-111111111111"`)
	mustNotContain(t, body, "Iron Man 3 (2013).manifest.json")
	// Errors render inside the row, not in a separate spanning row.
	mustNotContain(t, body, "row-detail")
}

func TestHandleHistoryUnidentifiedRipStillLinks(t *testing.T) {
	// A CD that failed identification has no artist/album/label; its row
	// must still have clickable text linking to the detail page.
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeCD, "/dev/sr1")
	m.Status = manifest.StatusError
	m.Errors = []string{"identifying CD: musicbrainz: http 503"}
	m.DetectedAt = time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	if err := manifest.Write(manifest.Path(root, m), m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	srv := newHandlerTestServer(t, "", root)
	body := get(t, srv, "/history").Body.String()
	mustContain(t, body, `<a href="/history/`+m.ID+`">Unidentified disc</a>`)
	mustContain(t, body, "musicbrainz: http 503")
	mustContain(t, body, "<th>Detected</th>")
	mustContain(t, body, "<td>"+m.DetectedAt.Local().Format("2006-01-02 15:04")+"</td>")
}

// --- GET /history/:id ---------------------------------------------------------

func TestHandleHistoryDetailUnknownID404s(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies, testdataMusic)
	rec := get(t, srv, "/history/no-such-id")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestHandleHistoryDetail(t *testing.T) {
	root := copyFixtureDir(t, testdataMovies)
	srv := newHandlerTestServer(t, root, "")
	const id = "11111111-1111-1111-1111-111111111111"
	manifestPath := filepath.Join(root, "Iron Man 3 (2013)", "Iron Man 3 (2013).manifest.json")

	// No log recorded yet (e.g. a rip from before per-rip logs).
	body := get(t, srv, "/history/"+id).Body.String()
	mustContain(t, body, "<h1>Iron Man 3 (2013)</h1>")
	mustContain(t, body, "No log was recorded for this rip.")
	mustContain(t, body, manifestPath)
	mustContain(t, body, `&#34;id&#34;: &#34;`+id+`&#34;`) // raw manifest JSON, escaped
	mustContain(t, body, `href="/confirm/`+id+`"`)
	mustContain(t, body, `<img class="cover-art" src="https://image.tmdb.org/t/p/w185/ironman3.jpg" alt="" referrerpolicy="no-referrer">`)

	if err := os.WriteFile(manifest.LogPath(manifestPath), []byte("level=INFO msg=\"blu-ray disc detected\"\n"), 0o644); err != nil {
		t.Fatalf("writing log: %v", err)
	}
	body = get(t, srv, "/history/"+id).Body.String()
	mustContain(t, body, `msg=&#34;blu-ray disc detected&#34;`)
	mustNotContain(t, body, "No log was recorded")
}

func TestHandleHistoryDetailCDShowsCoverArt(t *testing.T) {
	srv := newHandlerTestServer(t, "", testdataMusic)
	body := get(t, srv, "/history/55555555-5555-5555-5555-555555555555").Body.String()
	mustContain(t, body, `<img class="cover-art" src="https://coverartarchive.org/release/b3f0a4a1-4d05-4f2e-9c39-1f0d4a2f8c11/front-250"`)
}

func TestHandleHistoryFlagsWarningsOnCompleteRip(t *testing.T) {
	// "Warned Movie" is status complete but carries a warning — the case the
	// AC calls out explicitly: "a clean status with warnings is exactly the
	// case worth catching". It must be visually flagged even though its
	// status badge alone would look identical to a clean complete rip.
	srv := newHandlerTestServer(t, testdataMovies+"/Warned Movie (2019)", "")
	rec := get(t, srv, "/history")
	body := rec.Body.String()
	mustContain(t, body, "badge-complete")
	mustContain(t, body, "row-warning")
	mustContain(t, body, "low identification confidence")
}

func TestHandleConfirmShowsFailedTrack(t *testing.T) {
	// #96: a complete rip whose extra failed shows that track as failed,
	// with MakeMKV's reason, and the feature as ok.
	srv := newHandlerTestServer(t, testdataMovies+"/Warned Movie (2019)", "")
	body := get(t, srv, "/confirm/66666666-6666-6666-6666-666666666666").Body.String()
	mustContain(t, body, `<tr class="row-error">`)
	mustContain(t, body, `<span class="flag">Failed</span> Failed to save title 1`)
	mustContain(t, body, "<td>ok</td>")
}

func TestHandleConfirmFailedTrackHasNoRoleOverride(t *testing.T) {
	// A failed title has no file, so it must never be made the feature.
	// Tracks only exist once the rip has started, so #93's override lock
	// already covers it; this pins that down.
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	m.Status = manifest.StatusAnalyzing
	m.Identification.Title, m.Identification.Year = "Partial", 2020
	ok, failed := 0, 1
	m.Tracks = []manifest.Track{
		{MakeMKVIndex: &ok, Role: manifest.RoleFeature, Status: manifest.TrackStatusOK, OutputFile: "Partial (2020).mkv"},
		{MakeMKVIndex: &failed, Role: manifest.RoleExtra, Status: manifest.TrackStatusFailed, Error: "Failed to save title 1"},
	}
	if err := manifest.Write(manifest.Path(root, m), m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	srv := newHandlerTestServer(t, root, "")
	body := get(t, srv, "/confirm/"+m.ID).Body.String()
	mustNotContain(t, body, `hx-post="/api/tracks/`+m.ID+`/1/role"`)
}

// --- GET /api/queue ----------------------------------------------------------

func TestHandleQueuePanelFragment(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies+"/Ripping Now (2026)", "")
	rec := get(t, srv, "/api/queue")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	body := rec.Body.String()
	// A fragment, not a full page.
	mustNotContain(t, body, "<!doctype html>")
	mustContain(t, body, "badge-ripping")
	mustContain(t, body, `hx-get="/api/queue"`)
	mustContain(t, body, "every 3s")
	// outerHTML replaces the panel wholesale, re-arming its own poll.
	mustContain(t, body, `hx-swap="outerHTML"`)
}

// A finished rip drops out of the queue, but the panel keeps polling so the
// next disc shows up.
func TestHandleQueuePanelKeepsPollingOnceComplete(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies+"/Iron Man 3 (2013)", "")
	body := get(t, srv, "/api/queue").Body.String()
	mustContain(t, body, "No disc in the drive")
	mustContain(t, body, `hx-get="/api/queue"`)
	mustContain(t, body, "every 3s")
}

// A disc inserted after the page loaded must appear on the next poll.
func TestHandleQueuePanelPicksUpNewDisc(t *testing.T) {
	root := t.TempDir()
	srv := newHandlerTestServer(t, root, "")
	mustContain(t, get(t, srv, "/api/queue").Body.String(), "No disc in the drive")

	if err := os.CopyFS(filepath.Join(root, "Ripping Now (2026)"), os.DirFS(testdataMovies+"/Ripping Now (2026)")); err != nil {
		t.Fatalf("copying fixture: %v", err)
	}
	body := get(t, srv, "/api/queue").Body.String()
	mustContain(t, body, "RIPPING_NOW")
	mustContain(t, body, "badge-ripping")
	mustContain(t, body, `hx-get="/api/queue"`)
}

// --- POST /confirm/:id (#23) ------------------------------------------------

func TestHandleConfirmSubmitUnknownID404s(t *testing.T) {
	srv := newHandlerTestServer(t, t.TempDir(), t.TempDir())
	rec := post(t, srv, "/confirm/does-not-exist", url.Values{"tmdb_id": {"1"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestHandleConfirmSubmitBluRayCandidateSelect(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies+"/Pending Confirm (2026)")
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/confirm/44444444-4444-4444-4444-444444444444", url.Values{"tmdb_id": {"555"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	mustContain(t, body, "Pending Confirm")
	mustContain(t, body, "badge-ripping")

	m := readManifest(t, movies, "44444444-4444-4444-4444-444444444444")
	if m.Status != manifest.StatusRipping {
		t.Errorf("status = %q, want ripping", m.Status)
	}
	if !m.Identification.Confirmed {
		t.Error("Confirmed = false, want true")
	}
	if m.Identification.ConfirmedBy != "user" {
		t.Errorf("ConfirmedBy = %q, want user", m.Identification.ConfirmedBy)
	}
	if m.Identification.ConfirmedAt == nil {
		t.Error("ConfirmedAt is nil, want set")
	}
	if m.Identification.TMDBID == nil || *m.Identification.TMDBID != 555 {
		t.Errorf("TMDBID = %v, want 555", m.Identification.TMDBID)
	}
	if m.Identification.Title != "Pending Confirm" {
		t.Errorf("Title = %q, want %q", m.Identification.Title, "Pending Confirm")
	}
	if m.Identification.Year != 2026 {
		t.Errorf("Year = %d, want 2026", m.Identification.Year)
	}
	const poster = "https://image.tmdb.org/t/p/w185/pending.jpg"
	if m.Identification.CoverArtURL != poster {
		t.Errorf("CoverArtURL = %q, want %q", m.Identification.CoverArtURL, poster)
	}
	mustContain(t, get(t, srv, "/api/queue").Body.String(), `<img class="cover-art" src="`+poster+`"`)
}

func TestHandleConfirmPendingBluRayShowsPosters(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies, "")
	body := get(t, srv, "/confirm/44444444-4444-4444-4444-444444444444").Body.String()
	mustContain(t, body, `<img class="cover-candidate" src="https://image.tmdb.org/t/p/w185/pending.jpg" alt="" loading="lazy" referrerpolicy="no-referrer">`)
	// The second candidate has no poster, so exactly one renders.
	if n := strings.Count(body, `class="cover-candidate"`); n != 1 {
		t.Errorf("cover-candidate count = %d, want 1", n)
	}
}

func TestHandleConfirmPendingBluRayShowsTMDBDetails(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies, "")
	body := get(t, srv, "/confirm/44444444-4444-4444-4444-444444444444").Body.String()

	mustContain(t, body, "<dt>Main feature</dt><dd>2h10m7s</dd>")
	// Original title, release date, and runtime against the 130-minute feature.
	mustContain(t, body, "<br><small>Confirmación Pendiente · 2026-03-14 · 128 min (disc feature 2 min longer)</small>")
	mustContain(t, body, `<a href="https://www.themoviedb.org/movie/555" rel="noreferrer">TMDB 555</a>`)
	// The 390-character overview is cut short.
	mustContain(t, body, "A long synopsis sen…</small>")
	mustNotContain(t, body, strings.Repeat("A long synopsis sentence. ", 15))
	// 556 has no runtime and its original title matches, so it has no
	// details line: 555's is the only one.
	if n := strings.Count(body, "<br><small>"); n != 1 {
		t.Errorf("details lines = %d, want 1", n)
	}
}

func TestHandleConfirmSubmitBluRayUnknownCandidate(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies+"/Pending Confirm (2026)")
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/confirm/44444444-4444-4444-4444-444444444444", url.Values{"tmdb_id": {"999"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}

	m := readManifest(t, movies, "44444444-4444-4444-4444-444444444444")
	if m.Identification.Confirmed {
		t.Error("Confirmed = true, want false (rejected request must not mutate)")
	}
}

func TestHandleConfirmSubmitManualQuery(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies+"/Pending Confirm (2026)")
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/confirm/44444444-4444-4444-4444-444444444444", url.Values{"query": {"My Manual Title"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	m := readManifest(t, movies, "44444444-4444-4444-4444-444444444444")
	if !m.Identification.Confirmed || m.Identification.ConfirmedBy != "user" {
		t.Errorf("Confirmed/ConfirmedBy = %v/%q, want true/user", m.Identification.Confirmed, m.Identification.ConfirmedBy)
	}
	if m.Identification.Title != "My Manual Title" {
		t.Errorf("Title = %q, want %q", m.Identification.Title, "My Manual Title")
	}
	if m.Identification.TMDBID != nil {
		t.Errorf("TMDBID = %v, want nil (no candidate was looked up)", *m.Identification.TMDBID)
	}
	if m.Status != manifest.StatusRipping {
		t.Errorf("status = %q, want ripping", m.Status)
	}
}

func TestHandleConfirmSubmitNoSelectionOrQuery(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies+"/Pending Confirm (2026)")
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/confirm/44444444-4444-4444-4444-444444444444", url.Values{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleConfirmSubmitIdempotent(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies+"/Iron Man 3 (2013)")
	srv := newHandlerTestServer(t, movies, "")

	// Iron Man 3 is already confirmed and complete; a repeat confirm with a
	// *different* candidate must be a no-op, not relabel or restart it.
	rec := post(t, srv, "/confirm/11111111-1111-1111-1111-111111111111", url.Values{"tmdb_id": {"99861"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	m := readManifest(t, movies, "11111111-1111-1111-1111-111111111111")
	if m.Status != manifest.StatusComplete {
		t.Errorf("status = %q, want complete (must not restart the rip)", m.Status)
	}
	if m.Identification.TMDBID == nil || *m.Identification.TMDBID != 68721 {
		t.Errorf("TMDBID = %v, want unchanged 68721", m.Identification.TMDBID)
	}
	if m.Identification.Title != "Iron Man 3" {
		t.Errorf("Title = %q, want unchanged %q", m.Identification.Title, "Iron Man 3")
	}
}

func TestHandleConfirmSubmitCDCandidateSelect(t *testing.T) {
	music := copyFixtureDir(t, testdataMusic+"/Pending Artist/Pending CD (2026)")
	srv := newHandlerTestServer(t, "", music)

	rec := post(t, srv, "/confirm/77777777-7777-7777-7777-777777777777", url.Values{
		"mb_release_id": {"aaaa1111-1111-1111-1111-111111111111"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	m := readManifest(t, music, "77777777-7777-7777-7777-777777777777")
	if !m.Identification.Confirmed || m.Identification.ConfirmedBy != "user" {
		t.Errorf("Confirmed/ConfirmedBy = %v/%q, want true/user", m.Identification.Confirmed, m.Identification.ConfirmedBy)
	}
	if m.Identification.MBReleaseID != "aaaa1111-1111-1111-1111-111111111111" {
		t.Errorf("MBReleaseID = %q, want aaaa1111-...", m.Identification.MBReleaseID)
	}
	if m.Identification.MBReleaseGroupID != "bbbb2222-2222-2222-2222-222222222222" {
		t.Errorf("MBReleaseGroupID = %q, want bbbb2222-...", m.Identification.MBReleaseGroupID)
	}
	if m.Identification.Artist != "Pending Artist" || m.Identification.Album != "Pending Album (Early pressing) (Disc 2 of 2)" {
		t.Errorf("Artist/Album = %q/%q, want Pending Artist/Pending Album (Early pressing) (Disc 2 of 2)", m.Identification.Artist, m.Identification.Album)
	}
	if m.Status != manifest.StatusRipping {
		t.Errorf("status = %q, want ripping", m.Status)
	}
	const cover = "https://coverartarchive.org/release/aaaa1111-1111-1111-1111-111111111111/front-250"
	if m.Identification.CoverArtURL != cover {
		t.Errorf("CoverArtURL = %q, want %q", m.Identification.CoverArtURL, cover)
	}
	mustContain(t, get(t, srv, "/api/queue").Body.String(), `<img class="cover-art" src="`+cover+`"`)
}

func TestHandleConfirmSubmitCDManualQuery(t *testing.T) {
	music := copyFixtureDir(t, testdataMusic+"/Pending Artist/Pending CD (2026)")
	srv := newHandlerTestServer(t, "", music)

	rec := post(t, srv, "/confirm/77777777-7777-7777-7777-777777777777", url.Values{"query": {"Some Artist / Some Album"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	m := readManifest(t, music, "77777777-7777-7777-7777-777777777777")
	if m.Identification.Artist != "Some Artist" {
		t.Errorf("Artist = %q, want %q", m.Identification.Artist, "Some Artist")
	}
	if m.Identification.Album != "Some Album" {
		t.Errorf("Album = %q, want %q", m.Identification.Album, "Some Album")
	}
}

// --- POST /api/tracks/:id/:index/role (#23) --------------------------------

func TestHandleTrackRoleHappyPath(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/tracks/88888888-8888-8888-8888-888888888888/1/role", url.Values{"role": {"feature"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	mustContain(t, body, "set by user")
	mustNotContain(t, body, "row-flagged") // no longer alternate_cut

	m := readManifest(t, movies, "88888888-8888-8888-8888-888888888888")
	if m.Tracks[1].Role != manifest.RoleFeature {
		t.Errorf("Role = %q, want feature", m.Tracks[1].Role)
	}
	if m.Tracks[1].RoleReason != "set by user" {
		t.Errorf("RoleReason = %q, want %q", m.Tracks[1].RoleReason, "set by user")
	}
}

func TestHandleTrackRoleInvalidRole(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/tracks/88888888-8888-8888-8888-888888888888/1/role", url.Values{"role": {"bogus"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleTrackRoleUnknownIndex(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/tracks/88888888-8888-8888-8888-888888888888/99/role", url.Values{"role": {"feature"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleTrackRoleInvalidIndexSyntax(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/tracks/88888888-8888-8888-8888-888888888888/not-a-number/role", url.Values{"role": {"feature"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleTrackRoleUnknownManifestID(t *testing.T) {
	srv := newHandlerTestServer(t, t.TempDir(), t.TempDir())
	rec := post(t, srv, "/api/tracks/does-not-exist/0/role", url.Values{"role": {"feature"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestHandleTrackRoleRejectsCD(t *testing.T) {
	music := copyFixtureDir(t, testdataMusic+"/Jamestown Revival/The Education of a Wandering Man")
	srv := newHandlerTestServer(t, "", music)

	rec := post(t, srv, "/api/tracks/55555555-5555-5555-5555-555555555555/1/role", url.Values{"role": {"feature"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleTrackRoleLockedOnceComplete(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies+"/Iron Man 3 (2013)")
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/tracks/11111111-1111-1111-1111-111111111111/0/role", url.Values{"role": {"extra"}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}

	m := readManifest(t, movies, "11111111-1111-1111-1111-111111111111")
	if m.Tracks[0].Role != manifest.RoleFeature {
		t.Errorf("Role = %q, want unchanged feature (locked)", m.Tracks[0].Role)
	}
}

// --- POST /api/subtitles/:id/:stream_index/forced (#23) --------------------

func TestHandleSubtitleForcedHappyPathSet(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/subtitles/88888888-8888-8888-8888-888888888888/12/forced", url.Values{"forced": {"true"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	mustContain(t, rec.Body.String(), "set by user")

	m := readManifest(t, movies, "88888888-8888-8888-8888-888888888888")
	var sub *manifest.Subtitle
	for i := range m.Subtitles {
		if m.Subtitles[i].StreamIndex == 12 {
			sub = &m.Subtitles[i]
		}
	}
	if sub == nil || !sub.ForcedCandidate {
		t.Fatalf("stream 12 ForcedCandidate not set: %+v", sub)
	}
	if sub.ForcedCandidateReason == nil || *sub.ForcedCandidateReason != "set by user" {
		t.Errorf("ForcedCandidateReason = %v, want %q", sub.ForcedCandidateReason, "set by user")
	}
}

func TestHandleSubtitleForcedHappyPathClear(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/subtitles/88888888-8888-8888-8888-888888888888/7/forced", url.Values{"forced": {"false"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	mustContain(t, rec.Body.String(), "cleared by user")

	m := readManifest(t, movies, "88888888-8888-8888-8888-888888888888")
	var sub *manifest.Subtitle
	for i := range m.Subtitles {
		if m.Subtitles[i].StreamIndex == 7 {
			sub = &m.Subtitles[i]
		}
	}
	if sub == nil || sub.ForcedCandidate {
		t.Fatalf("stream 7 ForcedCandidate not cleared: %+v", sub)
	}
	if sub.ForcedCandidateReason == nil || *sub.ForcedCandidateReason != "cleared by user" {
		t.Errorf("ForcedCandidateReason = %v, want %q", sub.ForcedCandidateReason, "cleared by user")
	}
}

func TestHandleSubtitleForcedInvalidValue(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/subtitles/88888888-8888-8888-8888-888888888888/7/forced", url.Values{"forced": {"maybe"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleSubtitleForcedUnknownStreamIndex(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/subtitles/88888888-8888-8888-8888-888888888888/999/forced", url.Values{"forced": {"true"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleSubtitleForcedInvalidIndexSyntax(t *testing.T) {
	movies := overridableFixture(t)
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/subtitles/88888888-8888-8888-8888-888888888888/not-a-number/forced", url.Values{"forced": {"true"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleSubtitleForcedUnknownManifestID(t *testing.T) {
	srv := newHandlerTestServer(t, t.TempDir(), t.TempDir())
	rec := post(t, srv, "/api/subtitles/does-not-exist/7/forced", url.Values{"forced": {"true"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestHandleSubtitleForcedRejectsCD(t *testing.T) {
	music := copyFixtureDir(t, testdataMusic+"/Jamestown Revival/The Education of a Wandering Man")
	srv := newHandlerTestServer(t, "", music)

	rec := post(t, srv, "/api/subtitles/55555555-5555-5555-5555-555555555555/7/forced", url.Values{"forced": {"true"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleSubtitleForcedLockedOnceComplete(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies+"/Iron Man 3 (2013)")
	srv := newHandlerTestServer(t, movies, "")

	rec := post(t, srv, "/api/subtitles/11111111-1111-1111-1111-111111111111/7/forced", url.Values{"forced": {"false"}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}

	m := readManifest(t, movies, "11111111-1111-1111-1111-111111111111")
	var sub *manifest.Subtitle
	for i := range m.Subtitles {
		if m.Subtitles[i].StreamIndex == 7 {
			sub = &m.Subtitles[i]
		}
	}
	if sub == nil || !sub.ForcedCandidate {
		t.Fatalf("stream 7 ForcedCandidate changed despite lock: %+v", sub)
	}
}

// TestOverridesLockedByStatus covers #93: overrides are accepted only before
// the rip starts, since from ripping onward they could not change the
// output, and the confirm page renders them read-only to match.
func TestOverridesLockedByStatus(t *testing.T) {
	tests := []struct {
		status manifest.Status
		locked bool
	}{
		{manifest.StatusIdentifying, false},
		{manifest.StatusPendingConfirmation, false},
		{manifest.StatusRipping, true},
		{manifest.StatusAnalyzing, true},
		{manifest.StatusPendingOCR, true},
		{manifest.StatusComplete, true},
		{manifest.StatusError, true},
		{manifest.StatusCanceled, true},
	}
	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			wantCode := http.StatusOK
			if tt.locked {
				wantCode = http.StatusConflict
			}

			movies := fixtureWithStatus(t, tt.status)
			srv := newHandlerTestServer(t, movies, "")

			page := get(t, srv, "/confirm/"+inProgressID).Body.String()
			roleForm := `hx-post="/api/tracks/` + inProgressID + `/1/role"`
			forcedForm := `hx-post="/api/subtitles/` + inProgressID + `/12/forced"`
			if tt.locked {
				mustNotContain(t, page, roleForm)
				mustNotContain(t, page, forcedForm)
				mustContain(t, page, "Locked — rip already started")
			} else {
				mustContain(t, page, roleForm)
				mustContain(t, page, forcedForm)
				mustNotContain(t, page, "Locked — rip already started")
			}

			rec := post(t, srv, "/api/tracks/"+inProgressID+"/1/role", url.Values{"role": {"feature"}})
			if rec.Code != wantCode {
				t.Errorf("role: status = %d, want %d; body: %s", rec.Code, wantCode, rec.Body.String())
			}
			rec = post(t, srv, "/api/subtitles/"+inProgressID+"/12/forced", url.Values{"forced": {"true"}})
			if rec.Code != wantCode {
				t.Errorf("forced: status = %d, want %d; body: %s", rec.Code, wantCode, rec.Body.String())
			}

			m := readManifest(t, movies, inProgressID)
			if changed := m.Tracks[1].RoleReason == "set by user"; changed == tt.locked {
				t.Errorf("track 1 RoleReason = %q; locked = %v", m.Tracks[1].RoleReason, tt.locked)
			}
			for _, sub := range m.Subtitles {
				if sub.StreamIndex == 12 && sub.ForcedCandidate == tt.locked {
					t.Errorf("stream 12 ForcedCandidate = %v; locked = %v", sub.ForcedCandidate, tt.locked)
				}
			}
		})
	}
}

func TestDiscLabel(t *testing.T) {
	label := "IRON_MAN_3"
	tests := []struct {
		name string
		m    manifest.Manifest
		want string
	}{
		{"bluray volume label", manifest.Manifest{Disc: manifest.Disc{Type: manifest.DiscTypeBluRay, Label: &label}}, "IRON_MAN_3"},
		{"cd still reading", manifest.Manifest{Disc: manifest.Disc{Type: manifest.DiscTypeCD}}, "Unknown"},
		{"cd disc id only", manifest.Manifest{Disc: manifest.Disc{Type: manifest.DiscTypeCD, MBDiscID: "B_19i3Ud"}}, "B_19i3Ud"},
		{"cd top candidate", manifest.Manifest{
			Disc:           manifest.Disc{Type: manifest.DiscTypeCD, MBDiscID: "B_19i3Ud"},
			Identification: manifest.Identification{Candidates: []manifest.Candidate{{Artist: "A", Album: "B"}, {Artist: "C", Album: "D"}}},
		}, "A — B"},
		{"cd confirmed release", manifest.Manifest{
			Disc:           manifest.Disc{Type: manifest.DiscTypeCD, MBDiscID: "B_19i3Ud"},
			Identification: manifest.Identification{Artist: "C", Album: "D", Candidates: []manifest.Candidate{{Artist: "A", Album: "B"}}},
		}, "C — D"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := discLabel(&tt.m); got != tt.want {
				t.Errorf("discLabel = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandleQueueIdentifying(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeCD, "/dev/sr1")
	if err := manifest.Write(manifest.Path(root, m), m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	srv := newHandlerTestServer(t, "", root)
	body := get(t, srv, "/").Body.String()
	mustContain(t, body, "badge-identifying")
	mustContain(t, body, "Reading the disc and looking up candidates.")
	mustNotContain(t, body, "Confirm identification")
}

func TestHandleConfirmSubmitWhileIdentifyingStartsRip(t *testing.T) {
	// A confirm that lands before the pipeline has recorded candidates
	// (by URL, or from a page left open) must still move the rip on, not
	// leave it at identifying for the pipeline to bounce to pending.
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	if err := manifest.Write(manifest.Path(root, m), m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	srv := newHandlerTestServer(t, root, "")

	rec := post(t, srv, "/confirm/"+m.ID, url.Values{"query": {"Early Title"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	got := readManifest(t, root, m.ID)
	if !got.Identification.Confirmed || got.Status != manifest.StatusRipping {
		t.Errorf("confirmed=%v status=%q, want true %q", got.Identification.Confirmed, got.Status, manifest.StatusRipping)
	}
}

// --- GET /history/:id/delete_confirmation, DELETE /history/:id (#77) ---------

func TestHandleDeleteRip(t *testing.T) {
	const (
		ironMan   = "11111111-1111-1111-1111-111111111111" // BD complete
		badDisc   = "22222222-2222-2222-2222-222222222222" // BD error
		ripping   = "33333333-3333-3333-3333-333333333333"
		pending   = "44444444-4444-4444-4444-444444444444"
		jamestown = "55555555-5555-5555-5555-555555555555" // CD complete
		pendingCD = "77777777-7777-7777-7777-777777777777"
		analyzing = "88888888-8888-8888-8888-888888888888"
	)

	// fixture copies both testdata roots and drops a media file, an extras
	// file and a rip log beside each manifest, so a delete has more than the
	// manifest to remove.
	type roots struct{ movies, music string }
	fixture := func(t *testing.T) roots {
		r := roots{copyFixtureDir(t, testdataMovies), copyFixtureDir(t, testdataMusic)}
		for _, root := range []string{r.movies, r.music} {
			matches, _ := filepath.Glob(filepath.Join(root, "*", "*.manifest.json"))
			more, _ := filepath.Glob(filepath.Join(root, "*", "*", "*.manifest.json"))
			for _, mp := range append(matches, more...) {
				dir := filepath.Dir(mp)
				writeFile(t, filepath.Join(dir, "title_t00.mkv"), "media")
				writeFile(t, filepath.Join(dir, "extras", "title_t01.mkv"), "extra")
				writeFile(t, manifest.LogPath(mp), "log")
			}
		}
		return r
	}
	idSetup := func(id string) func(*testing.T) (string, string, string) {
		return func(t *testing.T) (string, string, string) {
			r := fixture(t)
			return r.movies, r.music, id
		}
	}

	tests := []struct {
		name string
		// setup returns the server's roots and the id to delete.
		setup    func(t *testing.T) (movies, music, id string)
		wantCode int      // for both GET and POST
		wantGone []string // relative to movies (m:) or music (c:) root; [0] is the rip dir
		wantKept []string
		wantLink bool // history detail shows "Delete rip"
		busy     bool // daemon is processing a disc
	}{
		{
			name: "blu-ray complete",
			setup: func(t *testing.T) (string, string, string) {
				r := fixture(t)
				return r.movies, r.music, ironMan
			},
			wantCode: http.StatusOK,
			wantGone: []string{"m:Iron Man 3 (2013)"},
			wantKept: []string{"m:", "m:Bad Disc (2020)", "c:Jamestown Revival"},
			wantLink: true,
		},
		{
			name: "blu-ray error",
			setup: func(t *testing.T) (string, string, string) {
				r := fixture(t)
				return r.movies, r.music, badDisc
			},
			wantCode: http.StatusOK,
			wantGone: []string{"m:Bad Disc (2020)"},
			wantKept: []string{"m:", "m:Iron Man 3 (2013)"},
			wantLink: true,
		},
		{
			name: "cd complete prunes empty artist dir",
			setup: func(t *testing.T) (string, string, string) {
				r := fixture(t)
				return r.movies, r.music, jamestown
			},
			wantCode: http.StatusOK,
			wantGone: []string{"c:Jamestown Revival/The Education of a Wandering Man", "c:Jamestown Revival"},
			wantKept: []string{"c:", "c:Pending Artist/Pending CD (2026)", "m:Iron Man 3 (2013)"},
			wantLink: true,
		},
		{
			name: "cd artist dir with another album is kept",
			setup: func(t *testing.T) (string, string, string) {
				r := fixture(t)
				writeFile(t, filepath.Join(r.music, "Jamestown Revival", "Other Album", "01.flac"), "x")
				return r.movies, r.music, jamestown
			},
			wantCode: http.StatusOK,
			wantGone: []string{"c:Jamestown Revival/The Education of a Wandering Man"},
			wantKept: []string{"c:Jamestown Revival/Other Album/01.flac"},
			wantLink: true,
		},
		{name: "ripping is refused", setup: idSetup(ripping), wantCode: http.StatusConflict, wantKept: []string{"m:Ripping Now (2026)/title_t00.mkv"}},
		{name: "pending_confirmation is refused", setup: idSetup(pending), wantCode: http.StatusConflict, wantKept: []string{"m:Pending Confirm (2026)/title_t00.mkv"}},
		{name: "analyzing is refused", setup: idSetup(analyzing), wantCode: http.StatusConflict, wantKept: []string{"m:In Progress (2026)/title_t00.mkv"}},
		{name: "pending cd is refused", setup: idSetup(pendingCD), wantCode: http.StatusConflict, wantKept: []string{"c:Pending Artist/Pending CD (2026)/title_t00.mkv"}},
		{name: "unknown id", setup: idSetup("no-such-id"), wantCode: http.StatusNotFound},
		{name: "path traversal id", setup: idSetup("..%2F.."), wantCode: http.StatusNotFound, wantKept: []string{"m:", "c:"}},
		{
			name: "manifest in the root itself is refused",
			setup: func(t *testing.T) (string, string, string) {
				root := t.TempDir()
				copyFile(t, filepath.Join(testdataMovies, "Iron Man 3 (2013)", "Iron Man 3 (2013).manifest.json"), filepath.Join(root, "Iron Man 3 (2013).manifest.json"))
				return root, "", ironMan
			},
			wantCode: http.StatusForbidden,
			wantKept: []string{"m:Iron Man 3 (2013).manifest.json"},
			wantLink: true,
		},
		{
			name: "directory holding another rip's manifest is refused",
			setup: func(t *testing.T) (string, string, string) {
				r := fixture(t)
				copyFile(t,
					filepath.Join(testdataMovies, "Bad Disc (2020)", "Bad Disc (2020).manifest.json"),
					filepath.Join(r.movies, "Iron Man 3 (2013)", "nested", "Bad Disc (2020).manifest.json"))
				if err := os.RemoveAll(filepath.Join(r.movies, "Bad Disc (2020)")); err != nil {
					t.Fatal(err)
				}
				return r.movies, r.music, ironMan
			},
			wantCode: http.StatusForbidden,
			wantKept: []string{"m:Iron Man 3 (2013)/title_t00.mkv"},
			wantLink: true,
		},
		{
			name:     "refused while the daemon is processing a disc",
			setup:    idSetup(ironMan),
			busy:     true,
			wantCode: http.StatusConflict,
			wantKept: []string{"m:Iron Man 3 (2013)/title_t00.mkv"},
			wantLink: true,
		},
		{
			name: "unparseable nested manifest is refused",
			setup: func(t *testing.T) (string, string, string) {
				r := fixture(t)
				writeFile(t, filepath.Join(r.movies, "Iron Man 3 (2013)", "nested", "Other.manifest.json"), "{truncated")
				return r.movies, r.music, ironMan
			},
			wantCode: http.StatusForbidden,
			wantKept: []string{"m:Iron Man 3 (2013)/title_t00.mkv"},
			wantLink: true,
		},
		{
			name: "directory that is another output root is refused",
			setup: func(t *testing.T) (string, string, string) {
				// music=/x, movies=/x/movies, manifest misplaced directly in
				// the movies root: its directory is inside music but is a root.
				music := t.TempDir()
				movies := filepath.Join(music, "movies")
				copyFile(t, filepath.Join(testdataMovies, "Iron Man 3 (2013)", "Iron Man 3 (2013).manifest.json"), filepath.Join(movies, "Iron Man 3 (2013).manifest.json"))
				return movies, music, ironMan
			},
			wantCode: http.StatusForbidden,
			wantKept: []string{"m:Iron Man 3 (2013).manifest.json"},
			wantLink: true,
		},
		{
			name: "nested roots: pruning stops at the inner root",
			setup: func(t *testing.T) (string, string, string) {
				music := t.TempDir()
				movies := filepath.Join(music, "movies")
				copyFile(t,
					filepath.Join(testdataMovies, "Iron Man 3 (2013)", "Iron Man 3 (2013).manifest.json"),
					filepath.Join(movies, "Iron Man 3 (2013)", "Iron Man 3 (2013).manifest.json"))
				for _, f := range []string{"title_t00.mkv", "extras/t01.mkv", "Iron Man 3 (2013).rip.txt"} {
					writeFile(t, filepath.Join(movies, "Iron Man 3 (2013)", f), "x")
				}
				return movies, music, ironMan
			},
			wantCode: http.StatusOK,
			wantGone: []string{"m:Iron Man 3 (2013)"},
			wantKept: []string{"m:"},
			wantLink: true,
		},
		{
			// WalkDir does not descend a symlinked directory, so the
			// manifest behind it is never found at all.
			name: "manifest behind a symlinked dir escaping the root is not found",
			setup: func(t *testing.T) (string, string, string) {
				outside := copyFixtureDir(t, testdataMovies+"/Iron Man 3 (2013)")
				root := t.TempDir()
				if err := os.Symlink(outside, filepath.Join(root, "Iron Man 3 (2013)")); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := os.Stat(filepath.Join(outside, "Iron Man 3 (2013).manifest.json")); err != nil {
						t.Errorf("manifest outside the root was touched: %v", err)
					}
				})
				return root, "", ironMan
			},
			wantCode: http.StatusNotFound,
			wantKept: []string{"m:Iron Man 3 (2013)"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			movies, music, id := tt.setup(t)
			srv := newHandlerTestServer(t, movies, music)
			if tt.busy {
				srv.disc.Lock() // the daemon is processing a disc
				t.Cleanup(srv.disc.Unlock)
			}
			resolve := func(rel string) string {
				root, p := movies, strings.TrimPrefix(rel, "m:")
				if strings.HasPrefix(rel, "c:") {
					root, p = music, strings.TrimPrefix(rel, "c:")
				}
				return filepath.Join(root, p)
			}

			detail := get(t, srv, "/history/"+id).Body.String()
			if got := strings.Contains(detail, `href="/history/`+id+`/delete_confirmation"`); got != tt.wantLink {
				t.Errorf("detail page delete link = %v, want %v", got, tt.wantLink)
			}

			rec := get(t, srv, "/history/"+id+"/delete_confirmation")
			if rec.Code != tt.wantCode {
				t.Fatalf("GET status = %d, want %d; body: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if tt.wantCode == http.StatusOK {
				body := rec.Body.String()
				mustContain(t, body, "permanently deletes ALL files")
				dir, err := filepath.EvalSymlinks(resolve(tt.wantGone[0]))
				if err != nil {
					t.Fatal(err)
				}
				mustContain(t, body, "<code>"+dir+"</code>")
				mustContain(t, body, "4 (") // manifest, log, media, extra
				mustContain(t, body, `hx-delete="/history/`+id+`"`)
			}

			req := httptest.NewRequest(http.MethodDelete, "/history/"+id, nil)
			rec = httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tt.wantCode {
				t.Fatalf("DELETE status = %d, want %d; body: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if !tt.busy {
				if !srv.disc.TryLock() {
					t.Fatal("DELETE left the disc mutex held")
				}
				srv.disc.Unlock()
			}
			if tt.wantCode == http.StatusOK {
				if loc := rec.Header().Get("HX-Redirect"); loc != "/history" {
					t.Errorf("HX-Redirect = %q, want /history", loc)
				}
			} else if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
				t.Errorf("error Content-Type = %q, want text/plain for the inline error", ct)
			}
			for _, rel := range tt.wantGone {
				if _, err := os.Lstat(resolve(rel)); !os.IsNotExist(err) {
					t.Errorf("%s still exists (err=%v)", rel, err)
				}
			}
			for _, rel := range tt.wantKept {
				if _, err := os.Lstat(resolve(rel)); err != nil {
					t.Errorf("%s was removed: %v", rel, err)
				}
			}
		})
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dst, string(data))
}

func TestHandleDeleteRipRejectsCrossOrigin(t *testing.T) {
	movies := copyFixtureDir(t, testdataMovies)
	srv := newHandlerTestServer(t, movies, "")
	dir := filepath.Join(movies, "Iron Man 3 (2013)")

	// Cross-site is refused and leaves the rip alone; same-origin (the
	// positive control) goes through, proving the refusal came from
	// CrossOriginProtection rather than another check.
	for _, tc := range []struct {
		site     string
		wantCode int
		wantKept bool
	}{
		{"cross-site", http.StatusForbidden, true},
		{"same-origin", http.StatusOK, false},
	} {
		req := httptest.NewRequest(http.MethodDelete, "/history/11111111-1111-1111-1111-111111111111", nil)
		req.Header.Set("Sec-Fetch-Site", tc.site)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: status = %d, want %d; body: %s", tc.site, rec.Code, tc.wantCode, rec.Body.String())
		}
		if _, err := os.Stat(dir); (err == nil) != tc.wantKept {
			t.Errorf("%s: rip dir exists = %v, want %v", tc.site, err == nil, tc.wantKept)
		}
	}
}

// A canceled rip is finished: off the queue, listed in history, deletable.
func TestCanceledRipIsFinished(t *testing.T) {
	movies := t.TempDir()
	m := manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")
	label := "Pulled Disc"
	m.Disc.Label = &label
	path := manifest.Path(movies, m)
	if err := manifest.Write(path, m); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	if err := manifest.Cancel(path, "disc removed before confirmation"); err != nil {
		t.Fatalf("canceling: %v", err)
	}
	srv := newHandlerTestServer(t, movies, t.TempDir())

	mustContain(t, get(t, srv, "/api/queue").Body.String(), "No disc in the drive")
	history := get(t, srv, "/history").Body.String()
	mustContain(t, history, "badge-canceled")
	mustContain(t, history, "disc removed before confirmation")
	mustContain(t, get(t, srv, "/history/"+m.ID).Body.String(), "delete_confirmation")

	// Never confirmed, and nothing will rip it: confirming is refused.
	mustNotContain(t, get(t, srv, "/confirm/"+m.ID).Body.String(), `hx-post="/confirm/`)
	if rec := post(t, srv, "/confirm/"+m.ID, url.Values{"query": {"Iron Man 3"}}); rec.Code != http.StatusConflict {
		t.Errorf("confirm status = %d, want 409", rec.Code)
	}
	if got, err := manifest.Read(path); err != nil || got.Identification.Confirmed {
		t.Errorf("canceled manifest confirmed (err %v)", err)
	}
}

// --- POST /cancel/:id --------------------------------------------------------

func TestHandleCancel(t *testing.T) {
	const id = "33333333-3333-3333-3333-333333333333"
	tests := []struct {
		name      string
		cancelRip func(string) bool
		wantCode  int
	}{
		{"active rip is canceled", func(got string) bool { return got == id }, http.StatusOK},
		{"not the active rip", func(string) bool { return false }, http.StatusConflict},
		{"no CancelRip", nil, http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newHandlerTestServer(t, testdataMovies, testdataMusic)
			srv.cancelRip = tt.cancelRip
			rec := post(t, srv, "/cancel/"+id, nil)
			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tt.wantCode, rec.Body)
			}
			wantRedirect := ""
			if tt.wantCode == http.StatusOK {
				wantRedirect = "/"
			}
			if got := rec.Header().Get("HX-Redirect"); got != wantRedirect {
				t.Errorf("HX-Redirect = %q, want %q", got, wantRedirect)
			}
		})
	}
}

func TestQueuePanelOffersCancel(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies, testdataMusic)
	body := get(t, srv, "/api/queue").Body.String()
	mustContain(t, body, `hx-post="/cancel/`)
	mustContain(t, body, "hx-confirm=")
}

// --- POST /history/:id/retry (#91) ------------------------------------------

// fakeRetrier blocks every rip with blocked (or none, if ""), reports
// replaces from Replaces, and records the manifest paths Retry and Replace
// were called with, failing with err if set.
type fakeRetrier struct {
	blocked      string
	replaces     bool
	err          error
	calls        []string
	replaceCalls []string
}

func (f *fakeRetrier) RetryBlocked(*manifest.Manifest) string { return f.blocked }

func (f *fakeRetrier) Retry(_ *manifest.Manifest, path string) error {
	f.calls = append(f.calls, path)
	return f.err
}

func (f *fakeRetrier) Replaces(*manifest.Manifest) bool { return f.replaces }

func (f *fakeRetrier) Replace(_ *manifest.Manifest, path string) error {
	f.replaceCalls = append(f.replaceCalls, path)
	return f.err
}

func TestHandleRetryRip(t *testing.T) {
	const (
		ironMan = "11111111-1111-1111-1111-111111111111" // BD complete
		badDisc = "22222222-2222-2222-2222-222222222222" // BD error
	)
	badDiscPath := filepath.Join("Bad Disc (2020)", "Bad Disc (2020).manifest.json")

	tests := []struct {
		name     string
		retrier  *fakeRetrier // nil: no Retrier configured
		id       string
		replace  bool   // POST /replace (#77) instead of /retry
		site     string // Sec-Fetch-Site; "" for same-origin
		wantCode int
		wantCall bool
		// wantDetail is in the history detail page's body.
		wantDetail string
	}{
		{
			name:       "retryable",
			retrier:    &fakeRetrier{},
			id:         badDisc,
			wantCode:   http.StatusOK,
			wantCall:   true,
			wantDetail: `hx-post="/history/` + badDisc + `/retry"`,
		},
		{
			name:       "replace",
			retrier:    &fakeRetrier{replaces: true},
			id:         badDisc,
			replace:    true,
			wantCode:   http.StatusOK,
			wantCall:   true,
			wantDetail: `hx-post="/history/` + badDisc + `/replace"`,
		},
		{
			name:       "replace refused",
			retrier:    &fakeRetrier{replaces: true, err: errors.New("nothing to replace")},
			id:         badDisc,
			replace:    true,
			wantCode:   http.StatusConflict,
			wantCall:   true,
			wantDetail: "Replace existing rip",
		},
		{
			name:     "replace cross-site",
			retrier:  &fakeRetrier{replaces: true},
			id:       badDisc,
			replace:  true,
			site:     "cross-site",
			wantCode: http.StatusForbidden,
		},
		{
			name:       "blocked",
			retrier:    &fakeRetrier{blocked: "disc gone"},
			id:         badDisc,
			wantCode:   http.StatusConflict,
			wantDetail: "disc gone",
		},
		{
			name:       "retry refused",
			retrier:    &fakeRetrier{err: errors.New("already queued")},
			id:         badDisc,
			wantCode:   http.StatusConflict,
			wantCall:   true,
			wantDetail: `hx-post="/history/` + badDisc + `/retry"`,
		},
		{
			name:       "no retrier",
			id:         badDisc,
			wantCode:   http.StatusConflict,
			wantDetail: "Retrying is not available.",
		},
		{
			name:     "cross-site",
			retrier:  &fakeRetrier{},
			id:       badDisc,
			site:     "cross-site",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "unknown id",
			retrier:  &fakeRetrier{},
			id:       "nope",
			wantCode: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Output.Movies = copyFixtureDir(t, testdataMovies)
			opts := Options{Config: cfg, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if tt.retrier != nil {
				opts.Retrier = tt.retrier
			}
			srv, err := New(opts)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			if tt.wantDetail != "" {
				if body := get(t, srv, "/history/"+tt.id).Body.String(); !strings.Contains(body, tt.wantDetail) {
					t.Errorf("history detail missing %q", tt.wantDetail)
				}
			}

			action := "/retry"
			if tt.replace {
				action = "/replace"
			}
			req := httptest.NewRequest(http.MethodPost, "/history/"+tt.id+action, nil)
			if tt.site != "" {
				req.Header.Set("Sec-Fetch-Site", tt.site)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if tt.wantCode == http.StatusOK && rec.Header().Get("HX-Redirect") != "/" {
				t.Errorf("HX-Redirect = %q, want /", rec.Header().Get("HX-Redirect"))
			}
			var calls []string
			if tt.retrier != nil {
				calls = tt.retrier.calls
				if tt.replace {
					if len(calls) > 0 {
						t.Fatalf("Replace also called Retry: %q", calls)
					}
					calls = tt.retrier.replaceCalls
				}
			}
			wantCalls := 0
			if tt.wantCall {
				wantCalls = 1
			}
			if len(calls) != wantCalls {
				t.Fatalf("Retry calls = %q, want %d", calls, wantCalls)
			}
			if wantCalls == 1 && calls[0] != filepath.Join(cfg.Output.Movies, badDiscPath) {
				t.Errorf("Retry path = %q, want the errored manifest's", calls[0])
			}
		})
	}

	t.Run("complete rip shows no retry", func(t *testing.T) {
		srv, err := New(Options{Config: func() *config.Config {
			cfg := config.Default()
			cfg.Output.Movies = testdataMovies
			return cfg
		}(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Retrier: &fakeRetrier{}})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if body := get(t, srv, "/history/"+ironMan).Body.String(); strings.Contains(body, "Retry rip") {
			t.Error("complete rip's detail page offers a retry")
		}
	})
}

// TestQueueShowsRetryableRip: with nothing active, the queue shows an errored
// rip whose disc is still in the drive, with its Retry button (#91).
func TestQueueShowsRetryableRip(t *testing.T) {
	movies := t.TempDir()
	rel := filepath.Join("Bad Disc (2020)", "Bad Disc (2020).manifest.json")
	copyFile(t, filepath.Join(testdataMovies, rel), filepath.Join(movies, rel))

	for _, tc := range []struct {
		blocked     string
		replaces    bool
		wantRetry   bool
		wantReplace bool
	}{
		{"", false, true, false},
		{"disc gone", false, false, false},
		{"", true, false, true}, // #77
		{"disc gone", true, false, false},
	} {
		cfg := config.Default()
		cfg.Output.Movies = movies
		srv, err := New(Options{Config: cfg, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Retrier: &fakeRetrier{blocked: tc.blocked, replaces: tc.replaces}})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		body := get(t, srv, "/api/queue").Body.String()
		if got := strings.Contains(body, "/retry"); got != tc.wantRetry {
			t.Errorf("blocked %q, replaces %v: queue shows retry = %v, want %v; body: %s", tc.blocked, tc.replaces, got, tc.wantRetry, body)
		}
		if got := strings.Contains(body, "/replace"); got != tc.wantReplace {
			t.Errorf("blocked %q, replaces %v: queue shows replace = %v, want %v; body: %s", tc.blocked, tc.replaces, got, tc.wantReplace, body)
		}
	}
}
