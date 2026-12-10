package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/bluray"
	"github.com/sarumont/ama/internal/disc"
	"github.com/sarumont/ama/internal/identify"
	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/radarr"
	"github.com/sarumont/ama/internal/subtitle"
	"github.com/sarumont/ama/internal/testutil"
)

// This file drives ripBluRay end to end with no external tools: makemkvcon
// replays recorded robot output from testdata/bluray/<fixture>, ffprobe,
// ffmpeg, pgsrip and mkvmerge are fakes that write the files the real tools
// would, and TMDB and Radarr are httptest servers.

const (
	testDevice   = "/dev/sr0"
	ironMan3ID   = 68721
	ironMan3Dir  = "Iron Man 3 (2013)"
	stagingToken = "STAGING"
)

// stageRecorder notes the manifest status each time the pipeline reaches an
// external tool, which is how the tests see status transitions: every tool
// call happens synchronously on the pipeline goroutine, between manifest
// writes, so exactly one manifest exists under root and its status is the
// one the pipeline last wrote.
type stageRecorder struct {
	t    *testing.T
	root string
	// skip is the ID of a manifest the pipeline is not writing: a rip a
	// Replace (#77) removes partway through.
	skip string

	mu     sync.Mutex
	stages []string
}

func (r *stageRecorder) observe(stage string) {
	if r == nil {
		return
	}
	m, _ := findManifest(r.t, r.root, r.skip)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stages = append(r.stages, stage+":"+string(m.Status))
}

func (r *stageRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.stages)
}

// findManifest returns the single manifest under root. Blu-ray manifests sit
// one level down: {root}/{id or Title (Year)}/{name}.manifest.json.
func findManifest(t *testing.T, root string, skipIDs ...string) (*manifest.Manifest, string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, "*", "*.manifest.json"))
	paths = slices.DeleteFunc(paths, func(p string) bool {
		m, err := manifest.Read(p)
		return err == nil && slices.Contains(skipIDs, m.ID)
	})
	if err != nil || len(paths) != 1 {
		t.Errorf("want exactly one manifest under %s, got %v (err %v)", root, paths, err)
		return &manifest.Manifest{}, ""
	}
	m, err := manifest.Read(paths[0])
	if err != nil {
		t.Errorf("reading %s: %v", paths[0], err)
		return &manifest.Manifest{}, paths[0]
	}
	return m, paths[0]
}

// fakeMakeMKV is a bluray.CommandRunner replaying testutil fixtures. The
// per-rip staging dir is replaced by STAGING in the lookup key, since its
// name embeds the manifest's random ID; for an mkv run it then writes a small
// placeholder file into the staging dir for every title the recording
// reports, as makemkvcon would.
type fakeMakeMKV struct {
	fixtures *testutil.FixtureRunner
	tempRoot string
	stages   *stageRecorder
	// onInfo, if set, runs when makemkvcon info is invoked; a non-nil error
	// is returned in place of the recorded output.
	onInfo func() error
	// ripStarted, if set, makes makemkvcon mkv hang like a wedged drive: it
	// writes a partial title, closes ripStarted and blocks until ctx is
	// cancelled.
	ripStarted chan struct{}
	// ripErr, if set, makes makemkvcon mkv write a partial title and fail
	// with it, like a drive read error mid-rip.
	ripErr error
	// onRipDone, if set, runs as a successful makemkvcon mkv is returning.
	onRipDone func()
}

var outputFileRecord = regexp.MustCompile(`^TINFO:\d+,27,0,"(.+)"$`)

func (f *fakeMakeMKV) Run(ctx context.Context, name string, onLine func([]byte) error, args ...string) error {
	key := slices.Clone(args)
	var staging string
	for i, a := range key {
		if strings.HasPrefix(a, f.tempRoot+string(filepath.Separator)) {
			staging, key[i] = a, stagingToken
		}
	}
	stage := "makemkvcon info"
	if staging != "" {
		stage = "makemkvcon mkv"
	}
	f.stages.observe(stage)
	if staging != "" && (f.ripStarted != nil || f.ripErr != nil) {
		if err := os.MkdirAll(staging, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(staging, "partial.mkv"), []byte("partial"), 0o644); err != nil {
			return err
		}
		if f.ripErr != nil {
			return f.ripErr
		}
		close(f.ripStarted)
		<-ctx.Done()
		return ctx.Err()
	}
	if staging == "" && f.onInfo != nil {
		if err := f.onInfo(); err != nil {
			return err
		}
	}

	stdout, err := f.fixtures.Run(ctx, name, key...)
	for _, line := range bytes.Split(bytes.TrimSuffix(stdout, []byte("\n")), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if staging != "" {
			if m := outputFileRecord.FindSubmatch(line); m != nil {
				if err := os.MkdirAll(staging, 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(staging, string(m[1])), []byte("placeholder mkv"), 0o644); err != nil {
					return err
				}
			}
		}
		if lerr := onLine(line); lerr != nil {
			return lerr
		}
	}
	if staging != "" && f.onRipDone != nil {
		f.onRipDone()
	}
	return err
}

// ffprobeStreams describes the main feature: video, audio, a full English
// PGS track and a much smaller English PGS track the forced-subtitle
// heuristic should flag.
const ffprobeStreams = `{"streams": [
  {"index": 0, "codec_name": "h264", "codec_type": "video"},
  {"index": 1, "codec_name": "truehd", "codec_type": "audio", "tags": {"language": "eng"}},
  {"index": 2, "codec_name": "hdmv_pgs_subtitle", "codec_type": "subtitle", "tags": {"language": "eng", "NUMBER_OF_BYTES": "30000000"}},
  {"index": 3, "codec_name": "hdmv_pgs_subtitle", "codec_type": "subtitle", "tags": {"language": "eng", "NUMBER_OF_BYTES": "400000"}}
]}`

// fakeSubtitleTools is a subtitle.CommandRunner standing in for ffprobe,
// ffmpeg, pgsrip and mkvmerge, writing whichever output file the real tool
// would.
type fakeSubtitleTools struct {
	stages *stageRecorder
}

func (f *fakeSubtitleTools) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.stages.observe(name)
	last := args[len(args)-1]
	switch name {
	case "ffprobe":
		return []byte(ffprobeStreams), nil
	case "ffmpeg":
		return nil, os.WriteFile(last, []byte("sup"), 0o644)
	case "pgsrip":
		srt := strings.TrimSuffix(last, ".sup") + ".srt"
		return nil, os.WriteFile(srt, []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), 0o644)
	case "mkvmerge":
		i := slices.Index(args, "-o")
		return nil, os.WriteFile(args[i+1], []byte("processed mkv"), 0o644)
	}
	return nil, fmt.Errorf("fakeSubtitleTools: unexpected tool %s", name)
}

// newTMDBServer answers /search/movie with two candidates, Iron Man 3 an
// exact match for the disc label, or 503 for every request when down.
// /movie/{id} gives a 130-minute runtime, or 429 when runtimeLimited.
func newTMDBServer(t *testing.T, down, runtimeLimited bool, calls, movieCalls *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if down {
			http.Error(w, `{"status_code": 0, "status_message": "down"}`, http.StatusServiceUnavailable)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/movie/") {
			movieCalls.Add(1)
			if runtimeLimited {
				http.Error(w, `{"status_code": 25, "status_message": "rate limited"}`, http.StatusTooManyRequests)
				return
			}
			_, _ = fmt.Fprint(w, `{"runtime": 130}`)
			return
		}
		if r.URL.Path != "/search/movie" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"total_pages": 1, "results": [
			{"id": %d, "title": "Iron Man 3", "release_date": "2013-04-18", "poster_path": "/im3.jpg", "popularity": 50},
			{"id": 1726, "title": "Iron Man", "release_date": "2008-04-30", "popularity": 40}
		]}`, ironMan3ID)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// radarrServer fakes the three Radarr endpoints notifyRadarr hits, noting the
// manifest status when the add arrives, the lookup term (which carries the
// TMDB ID being added) and the import scan path.
type radarrServer struct {
	*httptest.Server
	mu         sync.Mutex
	calls      []string
	lookupTerm string
	scanPath   string
}

func newRadarrServer(t *testing.T, failAdd bool, stages *stageRecorder) *radarrServer {
	s := &radarrServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/movie/lookup":
			s.lookupTerm = r.URL.Query().Get("term")
			_, _ = fmt.Fprintf(w, `[{"tmdbId": %d, "title": "Iron Man 3"}]`, ironMan3ID)
		case "POST /api/v3/movie":
			stages.observe("radarr add")
			if failAdd {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 7}`))
		case "POST /api/v3/command":
			var cmd struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&cmd)
			s.scanPath = cmd.Path
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 1}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *radarrServer) list() (calls []string, lookupTerm, scanPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls), s.lookupTerm, s.scanPath
}

// nonFatalTB turns FixtureRunner's Fatalf into Errorf. The fake makemkvcon
// runs on the pipeline goroutine, where FailNow is not allowed; with this a
// missing fixture surfaces as a test error plus a runner error the pipeline
// records, instead of a Goexit that buries the cause.
type nonFatalTB struct{ testing.TB }

func (n nonFatalTB) Fatalf(format string, args ...any) {
	n.Helper()
	n.Errorf(format, args...)
}

// writeBDMV creates a disc root whose BDMV/META/DL names title, or a bare
// BDMV directory with no metadata when title is empty.
func writeBDMV(t *testing.T, title string) string {
	t.Helper()
	root := t.TempDir()
	dl := filepath.Join(root, "BDMV", "META", "DL")
	if title == "" {
		dl = filepath.Join(root, "BDMV")
	}
	if err := os.MkdirAll(dl, 0o755); err != nil {
		t.Fatal(err)
	}
	if title == "" {
		return root
	}
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<disclib xmlns="urn:BDA:bdmv;disclib" xmlns:di="urn:BDA:bdmv;discinfo">
  <di:discinfo>
    <di:title><di:name>` + title + `</di:name></di:title>
    <di:language>eng</di:language>
  </di:discinfo>
</disclib>`
	if err := os.WriteFile(filepath.Join(dl, "bdmt_eng.xml"), []byte(xml), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// confirmation is what a user submits from the web UI's confirm page.
type confirmation struct {
	title  string
	year   int
	tmdbID int // 0 for a manual title with no TMDB match
}

// confirmViaManifest waits for the pipeline to ask for confirmation, then
// applies c the way web's confirm handler does: by writing the manifest.
func confirmViaManifest(t *testing.T, ctx context.Context, root string, c confirmation) {
	t.Helper()
	if err := applyConfirmation(waitForPending(t, ctx, root), c); err != nil {
		t.Fatalf("confirming: %v", err)
	}
}

// waitForPending waits for the single manifest under root to reach
// pending_confirmation and returns its path.
func waitForPending(t *testing.T, ctx context.Context, root string) string {
	t.Helper()
	for {
		paths, _ := filepath.Glob(filepath.Join(root, "*", "*.manifest.json"))
		if len(paths) == 1 {
			if m, err := manifest.Read(paths[0]); err == nil && m.Status == manifest.StatusPendingConfirmation {
				return paths[0]
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for pending_confirmation")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// fakeDrive is a disc.StatusChecker whose status the test sets; polls counts
// the detector's checks.
type fakeDrive struct{ status, polls atomic.Int32 }

func (f *fakeDrive) Status(string) (disc.DriveStatus, error) {
	f.polls.Add(1)
	return disc.DriveStatus(f.status.Load()), nil
}

func (f *fakeDrive) set(s disc.DriveStatus) { f.status.Store(int32(s)) }

// applyConfirmation writes c to the manifest at path as a user confirmation.
func applyConfirmation(path string, c confirmation) error {
	return manifest.Update(path, func(mm *manifest.Manifest) error {
		mm.Identification.Title = c.title
		mm.Identification.Year = c.year
		if c.tmdbID != 0 {
			id := c.tmdbID
			mm.Identification.TMDBID = &id
		}
		mm.Identification.Confirmed = true
		now := time.Now().UTC()
		mm.Identification.ConfirmedAt = &now
		mm.Identification.ConfirmedBy = "user"
		mm.Status = manifest.StatusRipping
		return nil
	})
}

// wantTrack is one expected manifest track. An empty file means the title
// failed to rip: it must be marked failed, with an error and no output.
type wantTrack struct {
	role  manifest.Role
	index int
	file  string
}

// Stage lists shared by several cases. Status stays pending_ocr from OCR
// until finish: notifyRadarr runs without a status of its own.
var (
	stagesFullRip = []string{
		"makemkvcon info:identifying",
		"makemkvcon mkv:ripping",
		"ffprobe:analyzing",
		"ffmpeg:pending_ocr",
		"pgsrip:pending_ocr",
		"ffmpeg:pending_ocr",
		"pgsrip:pending_ocr",
		"mkvmerge:pending_ocr",
		"radarr add:pending_ocr",
	}
	stagesFullRipNoRadarr = stagesFullRip[:len(stagesFullRip)-1]

	tracksStandard = []wantTrack{
		{manifest.RoleFeature, 0, ironMan3Dir + ".mkv"},
		{manifest.RoleExtra, 1, filepath.Join("extras", ironMan3Dir+"_t01.mkv")},
	}

	radarrAddAndScan = []string{"GET /api/v3/movie/lookup", "POST /api/v3/movie", "POST /api/v3/command"}

	ironMan3 = &confirmation{title: "Iron Man 3", year: 2013, tmdbID: ironMan3ID}
)

func TestRipBluRayPipeline(t *testing.T) {
	autoConfirm := 0.9

	tests := []struct {
		name        string
		fixture     string
		discTitle   string // BDMV META/DL title; "" for a disc with none
		volumeLabel string // UDF volume label; "" for none
		tmdbDown    bool
		// runtimeLimited answers TMDB /movie/{id} with 429.
		runtimeLimited bool
		threshold      *float64
		confirm        *confirmation // nil: expect auto-confirmation
		// confirmDuringInfo applies confirm while title info is read, before
		// the pipeline asks for confirmation.
		confirmDuringInfo bool
		failInfo          bool
		failAdd           bool
		// removeWhilePending pulls the disc (via a fake detector) once the
		// pipeline asks for confirmation.
		removeWhilePending bool
		// cancelDuringRip hangs makemkvcon mkv and cancels it via
		// cancelActive, as the web UI's Cancel button does.
		cancelDuringRip bool
		// ripFails makes makemkvcon mkv write a partial title and then fail.
		ripFails bool
		// cancelWhilePending cancels via cancelActive once the pipeline
		// asks for confirmation.
		cancelWhilePending bool
		// cancelAsRipEnds cancels via cancelActive as a successful
		// makemkvcon mkv returns, before the pipeline closes the window.
		cancelAsRipEnds bool
		// shutdownWhilePending cancels the daemon's context, as shutdown
		// does, once the pipeline asks for confirmation.
		shutdownWhilePending bool
		// retry runs the pipeline as a retry (#91) of an errored Iron Man 3
		// rip the user confirmed; retryOtherDisc gives that rip a different
		// disc label than the disc in the drive.
		retry          bool
		retryOtherDisc bool
		retryLabel     string // the errored rip's disc label; default discTitle
		// replace makes the retry a Replace (#77) of a completed Iron Man 3
		// rip already at its location.
		replace    bool
		wantMethod string // default "bdmv+tmdb"
		wantLabel  string // disc.label; default discTitle
		// freeBytes is the fake free space on output.temp and the library,
		// one filesystem; 0 means plenty.
		freeBytes uint64

		wantStatus    manifest.Status
		wantStages    []string
		wantTracks    []wantTrack
		wantWarnings  []string // substrings, in order
		wantErrors    []string // substrings, in order
		wantDir       string   // output dir under root
		wantTMDB      bool     // whether TMDB was queried at all
		wantRadarr    []string
		wantArr       *manifest.Arr // Added/ImportTriggered only
		wantProcessed bool
	}{
		{
			name:          "auto-confirm",
			fixture:       "standard",
			discTitle:     "Iron Man 3",
			threshold:     &autoConfirm,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			name:          "pending then confirmed via manifest write",
			fixture:       "standard",
			discTitle:     "Iron Man 3",
			confirm:       ironMan3,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			name:              "user confirm during title info beats auto-confirm",
			fixture:           "standard",
			discTitle:         "Iron Man 3",
			threshold:         &autoConfirm,
			confirm:           ironMan3,
			confirmDuringInfo: true,
			wantStatus:        manifest.StatusComplete,
			wantStages:        stagesFullRip,
			wantTracks:        tracksStandard,
			wantDir:           ironMan3Dir,
			wantTMDB:          true,
			wantRadarr:        radarrAddAndScan,
			wantArr:           &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed:     true,
		},
		{
			// Candidates are recorded before title info, so they survive.
			name:       "title info failure keeps candidates",
			fixture:    "empty",
			discTitle:  "Iron Man 3",
			threshold:  &autoConfirm,
			failInfo:   true,
			wantStatus: manifest.StatusError,
			wantStages: []string{"makemkvcon info:identifying"},
			wantErrors: []string{"reading title info"},
			wantTMDB:   true,
		},
		{
			// Every ReadDiscInfo failure wraps bluray.ErrNoMetadata today, so a
			// missing or unreadable META/DL is a warning; the recordError
			// branch beside it is unreachable.
			name:          "BDMV read error (no META/DL)",
			fixture:       "standard",
			confirm:       ironMan3,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantWarnings:  []string{"no BDMV metadata found"},
			wantDir:       ironMan3Dir,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// #90: no META/DL, but the volume label still finds and
			// auto-confirms the movie, so Radarr gets its TMDB ID.
			name:          "no META/DL falls back to the volume label",
			fixture:       "standard",
			volumeLabel:   "MARVELS_IRON_MAN_3_BLU_RAY",
			wantMethod:    "volume_label+tmdb",
			wantLabel:     "MARVELS_IRON_MAN_3_BLU_RAY",
			threshold:     &autoConfirm,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantWarnings:  []string{"no BDMV metadata found"},
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// A generic volume label normalizes to nothing: no TMDB search.
			name:          "generic volume label is not a query",
			fixture:       "standard",
			volumeLabel:   "BDROM",
			confirm:       ironMan3,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantWarnings:  []string{"no BDMV metadata found"},
			wantDir:       ironMan3Dir,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			name:          "TMDB down",
			fixture:       "standard",
			discTitle:     "Iron Man 3",
			tmdbDown:      true,
			threshold:     &autoConfirm,
			confirm:       ironMan3,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantWarnings:  []string{"tmdb search failed"},
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// #96: an extra failing leaves a complete rip with the feature,
			// the extra marked failed and a warning naming it.
			name:       "partial rip, extra failed",
			fixture:    "partial",
			discTitle:  "Iron Man 3",
			threshold:  &autoConfirm,
			wantStatus: manifest.StatusComplete,
			wantStages: stagesFullRip,
			wantTracks: []wantTrack{
				{manifest.RoleFeature, 0, ironMan3Dir + ".mkv"},
				{manifest.RoleExtra, 1, ""},
			},
			wantWarnings:  []string{"title 1 (extra) failed to rip: Failed to save title 1"},
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// #96: the feature failing still fails the rip.
			name:       "partial rip, feature failed",
			fixture:    "partial-feature",
			discTitle:  "Iron Man 3",
			threshold:  &autoConfirm,
			wantStatus: manifest.StatusError,
			wantStages: []string{"makemkvcon info:identifying", "makemkvcon mkv:ripping"},
			wantErrors: []string{"ripping: main feature (title 0) failed: Failed to save title 0"},
			wantDir:    ironMan3Dir,
			wantTMDB:   true,
		},
		{
			// #95: a rip that fails mid-way leaves no staging behind.
			name:       "rip fails mid-way",
			fixture:    "standard",
			discTitle:  "Iron Man 3",
			threshold:  &autoConfirm,
			ripFails:   true,
			wantStatus: manifest.StatusError,
			wantStages: []string{"makemkvcon info:identifying", "makemkvcon mkv:ripping"},
			wantErrors: []string{"ripping: makemkvcon: drive read error"},
			wantDir:    ironMan3Dir,
			wantTMDB:   true,
		},
		{
			// Title info is read at insertion; a different disc by rip time
			// must not be ripped under the first disc's roles.
			name:       "disc swapped after title info",
			fixture:    "swapped",
			discTitle:  "Iron Man 3",
			confirm:    ironMan3,
			wantStatus: manifest.StatusError,
			wantStages: []string{"makemkvcon info:identifying", "makemkvcon mkv:ripping"},
			wantErrors: []string{"matching ripped titles to title info: title 0 runs 7121s, title info said 7807s"},
			wantDir:    ironMan3Dir,
			wantTMDB:   true,
		},
		{
			// #94: pulling the disc while pending frees the pipeline.
			name:               "disc removed while pending",
			fixture:            "standard",
			discTitle:          "Iron Man 3",
			removeWhilePending: true,
			wantStatus:         manifest.StatusCanceled,
			wantStages:         []string{"makemkvcon info:identifying"},
			wantWarnings:       []string{"disc removed before confirmation"},
			wantTMDB:           true,
		},
		{
			// #99: a wedged rip canceled from the web UI stops, leaves no
			// staging behind and is marked canceled.
			name:            "canceled during rip",
			fixture:         "standard",
			discTitle:       "Iron Man 3",
			threshold:       &autoConfirm,
			cancelDuringRip: true,
			wantStatus:      manifest.StatusCanceled,
			wantStages:      []string{"makemkvcon info:identifying", "makemkvcon mkv:ripping"},
			wantWarnings:    []string{"canceled from the web UI"},
			wantErrors:      []string{"ripping: makemkvcon: context canceled"},
			wantDir:         ironMan3Dir,
			wantTMDB:        true,
		},
		{
			name:               "canceled while pending",
			fixture:            "standard",
			discTitle:          "Iron Man 3",
			cancelWhilePending: true,
			wantStatus:         manifest.StatusCanceled,
			wantStages:         []string{"makemkvcon info:identifying"},
			wantWarnings:       []string{"canceled from the web UI"},
			wantTMDB:           true,
		},
		{
			// #113: shutdown leaves the rip unfinished, so the disc stays in.
			name:                 "shutdown while pending",
			fixture:              "standard",
			discTitle:            "Iron Man 3",
			shutdownWhilePending: true,
			wantStatus:           manifest.StatusPendingConfirmation,
			wantStages:           []string{"makemkvcon info:identifying"},
			wantTMDB:             true,
		},
		{
			// A cancel accepted as makemkvcon finished still discards the
			// rip: nothing reaches the library.
			name:            "canceled as rip ends",
			fixture:         "standard",
			discTitle:       "Iron Man 3",
			threshold:       &autoConfirm,
			cancelAsRipEnds: true,
			wantStatus:      manifest.StatusCanceled,
			wantStages:      []string{"makemkvcon info:identifying", "makemkvcon mkv:ripping"},
			wantWarnings:    []string{"canceled from the web UI"},
			wantDir:         ironMan3Dir,
			wantTMDB:        true,
		},
		{
			// The first failed runtime lookup stops the rest; the rip goes on.
			name:           "TMDB runtime rate limited",
			fixture:        "standard",
			discTitle:      "Iron Man 3",
			runtimeLimited: true,
			threshold:      &autoConfirm,
			wantStatus:     manifest.StatusComplete,
			wantStages:     stagesFullRip,
			wantTracks:     tracksStandard,
			wantDir:        ironMan3Dir,
			wantTMDB:       true,
			wantRadarr:     radarrAddAndScan,
			wantArr:        &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed:  true,
		},
		{
			name:         "no feature (nothing ripped)",
			fixture:      "empty",
			discTitle:    "Iron Man 3",
			threshold:    &autoConfirm,
			wantStatus:   manifest.StatusComplete,
			wantStages:   []string{"makemkvcon info:identifying", "makemkvcon mkv:ripping", "radarr add:analyzing"},
			wantWarnings: []string{"no main feature was ripped; skipping subtitle analysis"},
			wantDir:      ironMan3Dir,
			wantTMDB:     true,
			wantRadarr:   radarrAddAndScan,
			wantArr:      &manifest.Arr{Added: true, ImportTriggered: true},
		},
		{
			name:          "Radarr add failure",
			fixture:       "standard",
			discTitle:     "Iron Man 3",
			threshold:     &autoConfirm,
			failAdd:       true,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantWarnings:  []string{"radarr add movie failed"},
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    []string{"GET /api/v3/movie/lookup", "POST /api/v3/movie"},
			wantProcessed: true,
		},
		{
			name:       "manual title skips Radarr",
			fixture:    "standard",
			discTitle:  "Iron Man 3",
			confirm:    &confirmation{title: "My Home Movie"},
			wantStatus: manifest.StatusComplete,
			wantStages: stagesFullRipNoRadarr,
			wantTracks: []wantTrack{
				{manifest.RoleFeature, 0, "My Home Movie.mkv"},
				{manifest.RoleExtra, 1, filepath.Join("extras", "My Home Movie_t01.mkv")},
			},
			wantDir:       "My Home Movie",
			wantTMDB:      true,
			wantProcessed: true,
		},
		{
			// Source titles 0, 2 (menu loops) and 4 (short commentary) fall
			// under --minlength=60, so the rip's 0 and 1 are source 1 and 3.
			name:       "--minlength renumbering",
			fixture:    "renumbered",
			discTitle:  "Iron Man 3",
			threshold:  &autoConfirm,
			wantStatus: manifest.StatusComplete,
			wantStages: stagesFullRip,
			wantTracks: []wantTrack{
				{manifest.RoleFeature, 1, ironMan3Dir + ".mkv"},
				{manifest.RoleExtra, 3, filepath.Join("extras", ironMan3Dir+"_t03.mkv")},
			},
			wantWarnings:  []string{`title 4 classified as "commentary" but makemkv.min_track_duration kept it from being ripped`},
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// No auto-confirm threshold and no confirmation: the retried
			// rip's confirmed identification is reused, and its manifest
			// (errors and all) replaced.
			name:          "retry reuses the confirmed identification",
			fixture:       "standard",
			discTitle:     "Iron Man 3",
			retry:         true,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// The archived rip's media is deleted, its manifest and log kept
			// as .replaced-* files, and the retry rips in its place.
			name:          "replace an archived rip",
			fixture:       "standard",
			discTitle:     "Iron Man 3",
			retry:         true,
			replace:       true,
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// #114: titles 0 and 1 (27.96 + 0.89 GB), a processed copy of
			// the feature and 1 GB headroom need ~57.8 GB; nothing is ripped.
			name:       "not enough free space",
			fixture:    "standard",
			discTitle:  "Iron Man 3",
			threshold:  &autoConfirm,
			freeBytes:  50_000_000_000,
			wantStatus: manifest.StatusError,
			wantStages: []string{"makemkvcon info:identifying"},
			wantErrors: []string{"checking free space: need ~57.8 GB on "},
			wantDir:    ironMan3Dir,
			wantTMDB:   true,
		},
		{
			// The errored rip fell back to the volume label; the BDMV title
			// read this time still names the same disc.
			name:          "retry of a rip named by its volume label",
			fixture:       "standard",
			discTitle:     "Iron Man 3",
			volumeLabel:   "IRON_MAN_3",
			retry:         true,
			retryLabel:    "IRON_MAN_3",
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			// The reverse: the errored rip had a BDMV title, this read falls
			// back to the volume label. Same disc once normalized; the
			// confirmed identification (and its method) is reused.
			name:          "retry falling back to the volume label",
			fixture:       "standard",
			volumeLabel:   "IRON_MAN_3",
			retry:         true,
			retryLabel:    "Iron Man 3",
			wantLabel:     "IRON_MAN_3",
			wantStatus:    manifest.StatusComplete,
			wantStages:    stagesFullRip,
			wantTracks:    tracksStandard,
			wantWarnings:  []string{"no BDMV metadata found"},
			wantDir:       ironMan3Dir,
			wantTMDB:      true,
			wantRadarr:    radarrAddAndScan,
			wantArr:       &manifest.Arr{Added: true, ImportTriggered: true},
			wantProcessed: true,
		},
		{
			name:           "retry with a different disc in the drive",
			fixture:        "empty",
			discTitle:      "Iron Man 3",
			retry:          true,
			retryOtherDisc: true,
			wantStatus:     manifest.StatusError,
			wantErrors:     []string{"ripping: drive read error", `retrying: the disc in the drive (label "Iron Man 3") is not this rip's disc`},
			wantDir:        ironMan3Dir,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			movies, temp := t.TempDir(), t.TempDir()
			stages := &stageRecorder{t: t, root: movies}
			var tmdbCalls, movieCalls atomic.Int32
			tmdbSrv := newTMDBServer(t, tt.tmdbDown, tt.runtimeLimited, &tmdbCalls, &movieCalls)
			radarrSrv := newRadarrServer(t, tt.failAdd, stages)

			cfg := config.Default()
			cfg.Output.Movies, cfg.Output.Temp = movies, temp
			cfg.TMDB.AutoConfirmThreshold = tt.threshold
			cfg.Disc.EjectOnComplete = true
			cfg.Radarr = config.Arr{Enabled: true, URL: radarrSrv.URL, APIKey: "key", QualityProfileID: 1}

			log := newTestLogger()
			tools := &fakeSubtitleTools{stages: stages}
			makemkv := &fakeMakeMKV{
				fixtures: testutil.NewFixtureRunner(nonFatalTB{t}, filepath.Join("testdata", "bluray", tt.fixture)),
				tempRoot: temp,
				stages:   stages,
			}
			switch {
			case tt.failInfo:
				makemkv.onInfo = func() error { return errors.New("makemkvcon: drive read error") }
			case tt.confirmDuringInfo:
				makemkv.onInfo = func() error {
					_, path := findManifest(t, movies)
					return applyConfirmation(path, *tt.confirm)
				}
			}
			if tt.cancelDuringRip {
				makemkv.ripStarted = make(chan struct{})
			}
			if tt.ripFails {
				makemkv.ripErr = errors.New("drive read error")
			}
			d := &daemon{
				cfg: cfg,
				log: log,
				bluray: &bluray.Client{
					Runner:           makemkv,
					MinLengthSeconds: cfg.MakeMKV.MinTrackDuration,
					Log:              log,
				},
				tmdb:             identify.New("token", tmdbSrv.Client(), tmdbSrv.URL),
				subtitleAnalyzer: &subtitle.Analyzer{Runner: tools, Log: log},
				subtitleConverter: &subtitle.Converter{
					Runner:    tools,
					TempDir:   temp,
					Languages: cfg.Subtitle.OCRLanguages,
					Log:       log,
				},
				subtitleMuxer: &subtitle.Muxer{Runner: tools, Log: log},
				radarr:        radarr.NewRadarr(cfg.Radarr, radarrSrv.Client()),
				statFS: func(string) (uint64, error) {
					if tt.freeBytes == 0 {
						return 1 << 50, nil
					}
					return tt.freeBytes, nil
				},
			}
			var ejects atomic.Int32
			var released atomic.Bool
			d.eject = func(context.Context) error {
				if !released.Load() {
					t.Error("ejected while the disc was still mounted")
				}
				ejects.Add(1)
				return nil
			}
			var drive fakeDrive
			if tt.removeWhilePending {
				drive.set(disc.StatusDiscOK)
				d.detector = disc.New(testDevice, time.Millisecond, &drive, 0)
				detectorCtx, stopDetector := context.WithCancel(ctx)
				detectorDone := make(chan struct{})
				go func() { defer close(detectorDone); d.detector.Run(detectorCtx) }()
				t.Cleanup(func() { stopDetector(); <-detectorDone })
				// runPipeline consumes the insertion before handleDisc runs.
				if ev := <-d.detector.Events(); ev.Type != disc.DiscInserted {
					t.Fatalf("first event = %v, want %v", ev.Type, disc.DiscInserted)
				}
			}

			var retry *retryOf
			if tt.retry {
				prior := manifest.New(manifest.DiscTypeBluRay, testDevice)
				prior.Status = manifest.StatusError
				prior.Errors = []string{"ripping: drive read error"}
				label := cmp.Or(tt.retryLabel, tt.discTitle)
				if tt.retryOtherDisc {
					label = "Other Disc"
				}
				prior.Disc.Label = &label
				// A rip an existing one stopped never left its {ID} dir.
				idPath := manifest.Path(movies, prior)
				tmdbID := ironMan3ID
				prior.Identification = manifest.Identification{
					Method:      "bdmv+tmdb",
					TMDBID:      &tmdbID,
					Title:       "Iron Man 3",
					Year:        2013,
					Confirmed:   true,
					ConfirmedBy: "user",
				}
				priorPath := manifest.Path(movies, prior)
				if tt.replace {
					priorPath = idPath
				}
				if err := manifest.Write(priorPath, prior); err != nil {
					t.Fatalf("writing errored manifest: %v", err)
				}
				retry = &retryOf{m: prior, path: priorPath, replace: tt.replace}
			}
			var archived *manifest.Manifest
			if tt.replace {
				archived = manifest.New(manifest.DiscTypeBluRay, testDevice)
				archived.Status = manifest.StatusComplete
				archived.Identification = retry.m.Identification
				archivedPath := manifest.Path(movies, archived)
				if err := manifest.Write(archivedPath, archived); err != nil {
					t.Fatal(err)
				}
				stages.skip = archived.ID
				for _, p := range []string{manifest.LogPath(archivedPath), filepath.Join(filepath.Dir(archivedPath), "Old Cut.mkv")} {
					if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tt.retry && !tt.retryOtherDisc {
				// The errored attempt's partial titles, left in staging, must
				// be gone before free space is checked.
				stale := filepath.Join(temp, retry.m.ID, "partial.mkv")
				if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(stale, []byte("partial"), 0o644); err != nil {
					t.Fatal(err)
				}
				statFS := d.statFS
				d.statFS = func(p string) (uint64, error) {
					if _, err := os.Stat(stale); err == nil {
						t.Error("errored attempt's staging still present at the free-space check")
					}
					return statFS(p)
				}
			}

			mounted := disc.MountedDisc{
				Kind:        disc.KindBluRay,
				Root:        writeBDMV(t, tt.discTitle),
				VolumeLabel: tt.volumeLabel,
				Release: func() error {
					released.Store(true)
					return nil
				},
			}
			// The daemon's context; cancelling it is a shutdown.
			daemonCtx, shutdown := context.WithCancel(ctx)
			defer shutdown()
			cancelByUser := func() {
				m, _ := findManifest(t, movies)
				if d.cancelActive("some-other-rip") {
					t.Error("cancelActive canceled a rip with a different id")
				}
				if !d.cancelActive(m.ID) {
					t.Error("cancelActive did not cancel the active rip")
				}
			}
			if tt.cancelAsRipEnds {
				makemkv.onRipDone = cancelByUser
			}
			done := make(chan struct{})
			var gotID string
			go func() {
				defer close(done)
				gotID = d.ripDisc(daemonCtx, testDevice, mounted, retry)
			}()
			// Registered after the TempDirs, so it runs before their removal:
			// a test that fails early still stops the pipeline first.
			t.Cleanup(func() { cancel(); <-done })
			if tt.confirm != nil && !tt.confirmDuringInfo {
				confirmViaManifest(t, ctx, movies, *tt.confirm)
			}
			if tt.removeWhilePending {
				waitForPending(t, ctx, movies)
				drive.set(disc.StatusNoDisc)
			}
			if tt.cancelDuringRip {
				select {
				case <-makemkv.ripStarted:
				case <-ctx.Done():
					t.Fatal("rip never started")
				}
				cancelByUser()
			}
			if tt.cancelWhilePending {
				waitForPending(t, ctx, movies)
				cancelByUser()
			}
			if tt.shutdownWhilePending {
				waitForPending(t, ctx, movies)
				shutdown()
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("ripBluRay did not return")
			}
			if tt.removeWhilePending {
				// The next insertion is left for runPipeline, not swallowed.
				drive.set(disc.StatusDiscOK)
				select {
				case ev := <-d.detector.Events():
					if ev.Type != disc.DiscInserted {
						t.Errorf("next event = %v, want %v", ev.Type, disc.DiscInserted)
					}
				case <-ctx.Done():
					t.Fatal("no insertion event after the disc was re-inserted")
				}
			}

			m, path := findManifest(t, movies)
			if tt.wantStatus == manifest.StatusComplete && d.cancelActive(m.ID) {
				t.Error("cancelActive accepted a cancel after the disc was read")
			}
			wantID := m.ID
			switch {
			case tt.retryOtherDisc, tt.removeWhilePending:
				wantID = "" // no rip of the disc now in the drive
			case tt.retry && m.ID != retry.m.ID:
				t.Errorf("manifest id = %q, want the retried rip's %q", m.ID, retry.m.ID)
			}
			if gotID != wantID {
				t.Errorf("ripDisc returned id %q, want %q", gotID, wantID)
			}
			// #113: every finished rip ejects, errored and canceled ones too;
			// not one whose disc already left, nor one shutdown interrupted.
			wantEjects := int32(1)
			if wantID == "" || tt.shutdownWhilePending {
				wantEjects = 0
			}
			if got := ejects.Load(); got != wantEjects {
				t.Errorf("ejects = %d, want %d", got, wantEjects)
			}
			wantDir := tt.wantDir
			if wantDir == "" {
				wantDir = m.ID // never confirmed, so never relocated
			}
			dir := filepath.Join(movies, wantDir)
			if got := filepath.Dir(path); got != dir {
				t.Errorf("manifest dir = %q, want %q", got, dir)
			}
			if m.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", m.Status, tt.wantStatus)
			}
			if archived != nil {
				if _, err := os.Stat(filepath.Join(dir, "Old Cut.mkv")); !os.IsNotExist(err) {
					t.Errorf("replaced rip's media still present: %v", err)
				}
				kept, _ := filepath.Glob(filepath.Join(dir, "*.replaced-*"))
				if len(kept) != 2 {
					t.Errorf("replaced rip's kept files = %q, want its manifest and log", kept)
				}
				for _, p := range kept {
					if strings.Contains(p, ".manifest.json.") {
						if old, err := manifest.Read(p); err != nil || old.ID != archived.ID {
							t.Errorf("kept manifest %s: id %v, err %v; want %s", p, old, err, archived.ID)
						}
					}
				}
			}
			if got := stages.list(); !slices.Equal(got, tt.wantStages) {
				t.Errorf("stages:\n got  %q\n want %q", got, tt.wantStages)
			}
			checkMessages(t, "warnings", m.Warnings, tt.wantWarnings)
			checkMessages(t, "errors", m.Errors, tt.wantErrors)

			if got := tmdbCalls.Load() > 0; got != tt.wantTMDB {
				t.Errorf("TMDB queried = %v, want %v", got, tt.wantTMDB)
			}
			wantConfirmedBy := "auto"
			switch {
			case tt.confirm != nil, tt.retry:
				wantConfirmedBy = "user"
			case tt.removeWhilePending, tt.cancelWhilePending, tt.shutdownWhilePending:
				wantConfirmedBy = ""
			case tt.failInfo:
				wantConfirmedBy = ""
				if len(m.Identification.Candidates) == 0 {
					t.Error("candidates not recorded before title info failed")
				}
			}
			if m.Identification.ConfirmedBy != wantConfirmedBy {
				t.Errorf("confirmed_by = %q, want %q", m.Identification.ConfirmedBy, wantConfirmedBy)
			}
			wantMethod, wantLabel := cmp.Or(tt.wantMethod, "bdmv+tmdb"), cmp.Or(tt.wantLabel, tt.discTitle)
			if m.Identification.Method != wantMethod {
				t.Errorf("method = %q, want %q", m.Identification.Method, wantMethod)
			}
			if got := derefString(m.Disc.Label); !tt.retryOtherDisc && got != wantLabel {
				t.Errorf("disc label = %q, want %q", got, wantLabel)
			}
			// Title info and TMDB runtimes are recorded before confirmation.
			if tt.fixture == "standard" && m.Disc.FeatureDurationSeconds != 7807 {
				t.Errorf("feature_duration_seconds = %d, want 7807", m.Disc.FeatureDurationSeconds)
			}
			wantRuntime := 130
			if tt.runtimeLimited {
				wantRuntime = 0
				if n := movieCalls.Load(); n != 1 {
					t.Errorf("TMDB /movie calls = %d, want 1 (stop at the first failure)", n)
				}
			}
			for _, c := range m.Identification.Candidates {
				if c.RuntimeMinutes != wantRuntime {
					t.Errorf("candidate %d runtime_minutes = %d, want %d", c.TMDBID, c.RuntimeMinutes, wantRuntime)
				}
			}
			if id := m.Identification.TMDBID; wantConfirmedBy == "auto" && id != nil && *id == ironMan3ID {
				if want := "https://image.tmdb.org/t/p/w185/im3.jpg"; m.Identification.CoverArtURL != want {
					t.Errorf("cover_art_url = %q, want %q", m.Identification.CoverArtURL, want)
				}
			}

			if len(m.Tracks) != len(tt.wantTracks) {
				t.Fatalf("tracks = %+v, want %d", m.Tracks, len(tt.wantTracks))
			}
			for i, want := range tt.wantTracks {
				got := m.Tracks[i]
				if got.Role != want.role || got.MakeMKVIndex == nil || *got.MakeMKVIndex != want.index || got.OutputFile != want.file {
					idx := -1
					if got.MakeMKVIndex != nil {
						idx = *got.MakeMKVIndex
					}
					t.Errorf("track %d = {%s %d %q}, want {%s %d %q}", i, got.Role, idx, got.OutputFile, want.role, want.index, want.file)
				}
				if want.file == "" {
					if got.Status != manifest.TrackStatusFailed || got.Error == "" {
						t.Errorf("track %d status = %q, error = %q, want failed with an error", i, got.Status, got.Error)
					}
					continue
				}
				if got.Status != manifest.TrackStatusOK || got.Error != "" {
					t.Errorf("track %d status = %q, error = %q, want ok", i, got.Status, got.Error)
				}
				if _, err := os.Stat(filepath.Join(dir, want.file)); err != nil {
					t.Errorf("track %d output missing: %v", i, err)
				}
			}
			if len(tt.wantTracks) > 0 {
				// The final 100% PRGV always lands, whatever the throttle dropped.
				if p := m.Progress; tt.fixture == "standard" && (p == nil || p.Operation != "Saving all titles to MKV files" || p.Percent != 100) {
					t.Errorf("progress = %+v, want the rip's final PRGV", p)
				}
				if m.Output.MainFeature != tt.wantTracks[0].file {
					t.Errorf("main_feature = %q, want %q", m.Output.MainFeature, tt.wantTracks[0].file)
				}
				if m.Output.Path != dir+string(filepath.Separator) {
					t.Errorf("output.path = %q, want %q", m.Output.Path, dir+string(filepath.Separator))
				}
			}

			checkSubtitles(t, m, dir, tt.wantProcessed)

			calls, lookupTerm, scanPath := radarrSrv.list()
			if !slices.Equal(calls, tt.wantRadarr) {
				t.Errorf("radarr calls = %q, want %q", calls, tt.wantRadarr)
			}
			// Every case that reaches Radarr confirms Iron Man 3.
			if want := fmt.Sprintf("tmdb:%d", ironMan3ID); len(calls) > 0 && lookupTerm != want {
				t.Errorf("radarr lookup term = %q, want %q", lookupTerm, want)
			}
			if slices.Contains(calls, "POST /api/v3/command") && scanPath != dir {
				t.Errorf("radarr scan path = %q, want %q", scanPath, dir)
			}
			switch {
			case tt.wantArr == nil && m.Radarr != nil:
				t.Errorf("radarr = %+v, want none recorded", m.Radarr)
			case tt.wantArr != nil && m.Radarr == nil:
				t.Error("radarr status not recorded")
			case tt.wantArr != nil && (m.Radarr.Added != tt.wantArr.Added || m.Radarr.ImportTriggered != tt.wantArr.ImportTriggered):
				t.Errorf("radarr = {added %v, import %v}, want {added %v, import %v}",
					m.Radarr.Added, m.Radarr.ImportTriggered, tt.wantArr.Added, tt.wantArr.ImportTriggered)
			}

			// #95: no rip, however it ends, leaves its staging dir behind.
			if _, err := os.Stat(filepath.Join(temp, m.ID)); !os.IsNotExist(err) {
				t.Errorf("staging dir still present (stat err %v)", err)
			}
		})
	}
}

// checkMessages asserts got holds exactly one entry per want, each containing
// the matching substring.
func checkMessages(t *testing.T, kind string, got, want []string) {
	t.Helper()
	ok := len(got) == len(want)
	for i := 0; ok && i < len(want); i++ {
		ok = strings.Contains(got[i], want[i])
	}
	if !ok {
		t.Errorf("%s = %q, want entries containing %q", kind, got, want)
	}
}

// checkSubtitles asserts the feature's two PGS streams were analysed, the
// smaller one flagged forced, both OCRed, and the processed MKV and sidecar
// written beside the feature — or, when wantProcessed is false, that
// subtitle processing never ran.
func checkSubtitles(t *testing.T, m *manifest.Manifest, dir string, wantProcessed bool) {
	t.Helper()
	if !wantProcessed {
		if len(m.Subtitles) != 0 || m.Output.ProcessedFeature != "" {
			t.Errorf("subtitles = %+v, processed_feature = %q; want no subtitle processing", m.Subtitles, m.Output.ProcessedFeature)
		}
		return
	}
	wantProcessedName := strings.TrimSuffix(m.Output.MainFeature, ".mkv") + subtitle.ProcessedSuffix
	if m.Output.ProcessedFeature != wantProcessedName {
		t.Errorf("processed_feature = %q, want %q", m.Output.ProcessedFeature, wantProcessedName)
	}
	if _, err := os.Stat(filepath.Join(dir, wantProcessedName)); err != nil {
		t.Errorf("processed feature missing: %v", err)
	}
	if _, err := os.Stat(subtitle.SidecarPath(filepath.Join(dir, m.Output.MainFeature))); err != nil {
		t.Errorf("subtitle sidecar missing: %v", err)
	}

	type sub struct {
		Index             int
		Forced, Converted bool
	}
	var got []sub
	for _, s := range m.Subtitles {
		got = append(got, sub{s.StreamIndex, s.ForcedCandidate, s.Converted})
	}
	want := []sub{{2, false, true}, {3, true, true}}
	if !slices.Equal(got, want) {
		t.Errorf("subtitles = %+v, want %+v", got, want)
	}
}
