package web

// This file implements the three read-only views (queue, confirm, history)
// and the /api/queue HTMX polling fragment. None of these handlers ever
// mutate a manifest — see docs/CLAUDE.md, "Web UI is read-mostly": the only
// mutating actions (confirm identification, override a track's role, set a
// forced subtitle) are wired into confirm.html as hx-post targets but their
// handlers are issue #23's scope, not this one's.
//
// # Data access is a placeholder
//
// There is no daemon yet (#13 is future work), so there is no in-memory
// pipeline/manifest store for these handlers to read from. Until #13 lands,
// the filesystem is the only source of truth available here: loadManifests
// walks the configured output roots and reads every *.manifest.json it
// finds, on every request. That is the "current disc" heuristic in
// handleQueue too — the one manifest that is not yet complete or errored is
// treated as "active", since docs/CLAUDE.md guarantees at most one rip is
// ever in flight ("the drive is the queue"). #13's daemon wiring will very
// likely replace this whole file's data access with real in-memory state
// that the rip pipeline updates directly; when it does, re-walking and
// re-parsing every manifest on every request should go away in favor of
// that. This is deliberately not built out further than today's need.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sarumont/ama/internal/manifest"
)

// historyLimit caps how many past rips history.html shows, newest first.
// There is no pagination UI for v1 — a large library still renders a usable
// page with a note that older rips are cut off, rather than an unbounded
// table.
const historyLimit = 50

// manifestEntry pairs a parsed manifest with the path it was read from, so
// history.html can link back to the manifest.json file on disk.
type manifestEntry struct {
	Manifest *manifest.Manifest
	Path     string
}

// loadManifests discovers every manifest.json under the configured output
// roots. A root that does not exist yet (nothing has been ripped there) is
// treated as empty rather than an error. A manifest that fails to parse is
// logged and skipped rather than failing the whole page — one corrupt file
// should not take down the queue/history views for every other rip.
func (s *Server) loadManifests() ([]manifestEntry, error) {
	var out []manifestEntry
	for _, root := range []string{s.cfg.Output.Movies, s.cfg.Output.Music} {
		if root == "" {
			continue
		}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return fs.SkipDir
				}
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".manifest.json") {
				return nil
			}
			m, rerr := manifest.Read(p)
			if rerr != nil {
				s.log.Warn("skipping unreadable manifest", "path", p, "err", rerr)
				return nil
			}
			out = append(out, manifestEntry{Manifest: m, Path: p})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("scanning %s: %w", root, err)
		}
	}
	return out, nil
}

// findManifest returns the entry whose manifest has the given id, and
// whether one was found.
func findManifest(entries []manifestEntry, id string) (manifestEntry, bool) {
	for _, e := range entries {
		if e.Manifest.ID == id {
			return e, true
		}
	}
	return manifestEntry{}, false
}

// --- Queue ("/") ---------------------------------------------------------

// queueViewData is the "/" view model.
type queueViewData struct {
	CurrentPath string
	// Current is nil for the empty state: no disc in the drive.
	Current *statusView
}

// statusView is the template-ready view of the currently active manifest,
// shared between the inline render in queue.html and the standalone
// /api/queue fragment (handleQueuePanel), which is why every field here is
// already display-safe (manifest.Manifest's pointer fields resolved, times
// and sizes formatted) rather than the raw manifest types.
type statusView struct {
	ID         string
	Status     string
	DiscLabel  string
	Device     string
	DiscType   string
	Title      string // BD title, or "Artist — Album" for CD; "" if not yet identified
	CoverArt   string // confirmed CD cover or Blu-ray poster thumbnail URL; "" if none
	Year       int
	TrackCount int
	OCRDone    int
	OCRTotal   int
	// ProgressOp and ProgressPercent are the rip tool's last progress
	// report; ProgressOp is "" until one arrives.
	ProgressOp      string
	ProgressPercent int
	Warnings        []string
	Errors          []string
	// Retryable is set for an errored rip whose disc is still in the drive
	// (#91), the only kind of errored rip the queue shows.
	Retryable bool
	// Replaces is set for a Retryable rip stopped by an existing rip at its
	// location, which it must replace instead (#77).
	Replaces bool
}

func buildStatusView(m *manifest.Manifest) statusView {
	v := statusView{
		ID:         m.ID,
		Status:     string(m.Status),
		DiscLabel:  discLabel(m),
		Device:     m.Disc.Device,
		DiscType:   string(m.Disc.Type),
		Year:       m.Identification.Year,
		CoverArt:   m.Identification.CoverArtURL,
		TrackCount: len(m.Tracks),
		Warnings:   m.Warnings,
		Errors:     m.Errors,
	}
	if m.Disc.Type == manifest.DiscTypeCD {
		v.Title = joinNonEmpty(" — ", m.Identification.Artist, m.Identification.Album)
	} else {
		v.Title = m.Identification.Title
	}
	if p := m.Progress; p != nil {
		v.ProgressOp = p.Operation
		v.ProgressPercent = int(p.Percent)
	}
	for _, sub := range m.Subtitles {
		v.OCRTotal++
		if sub.Converted {
			v.OCRDone++
		}
	}
	return v
}

// discLabel is what the queue shows as a disc's label. Blu-rays have a
// volume label. Audio CDs have none, so a CD shows its identified Artist —
// Album (the confirmed release, else the top candidate), else its MusicBrainz
// disc ID.
func discLabel(m *manifest.Manifest) string {
	if m.Disc.Type != manifest.DiscTypeCD {
		return derefStringOr(m.Disc.Label, "Unknown")
	}
	if l := joinNonEmpty(" — ", m.Identification.Artist, m.Identification.Album); l != "" {
		return l
	}
	if cs := m.Identification.Candidates; len(cs) > 0 {
		if l := joinNonEmpty(" — ", cs[0].Artist, cs[0].Album); l != "" {
			return l
		}
	}
	if m.Disc.MBDiscID != "" {
		return m.Disc.MBDiscID
	}
	return "Unknown"
}

// handleQueue renders the "/" view: the one disc currently in the drive, if
// any. See activeQueueView for which manifest counts as current.
func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	data, err := s.activeQueueView()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Error", "Could not read manifests.")
		return
	}
	data.CurrentPath = r.URL.Path
	s.render(w, http.StatusOK, "queue.html", data)
}

// handleQueuePanel returns the HTMX fragment the queue page polls
// (GET /api/queue). It renders queue.html's "queue-panel" template directly
// rather than a full page — HTMX swaps this straight into the DOM. It
// re-picks the active manifest on every poll, so a newly inserted disc
// replaces a finished one (or the empty state) without a page refresh.
func (s *Server) handleQueuePanel(w http.ResponseWriter, _ *http.Request) {
	data, err := s.activeQueueView()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// Buffer like render() so a template error yields a 500, not a partial 200.
	var buf bytes.Buffer
	if err := s.pages["queue.html"].ExecuteTemplate(&buf, "queue-panel", data); err != nil {
		s.log.Error("rendering template", "template", "queue-panel", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// activeQueueView builds the queue view model. "Current" is whichever
// manifest is not yet finished (isLocked); per docs/CLAUDE.md there is never
// more than one ("no background queue"), but if data on disk ever violates
// that (e.g. a stale manifest left by a crash), the most recently detected
// one wins rather than an arbitrary one. With none, an errored rip that can
// be retried (its disc is still in the drive, #91) is shown instead.
func (s *Server) activeQueueView() (queueViewData, error) {
	entries, err := s.loadManifests()
	if err != nil {
		return queueViewData{}, err
	}

	var active, retryable *manifest.Manifest
	for _, e := range entries {
		m := e.Manifest
		if m.Status == manifest.StatusError && s.retryBlocked(m) == "" {
			retryable = m
		}
		if isLocked(m) {
			continue
		}
		if active == nil || m.DetectedAt.After(active.DetectedAt) {
			active = m
		}
	}

	var data queueViewData
	switch {
	case active != nil:
		v := buildStatusView(active)
		data.Current = &v
	case retryable != nil:
		v := buildStatusView(retryable)
		v.Retryable = true
		v.Replaces = s.retry.Replaces(retryable)
		data.Current = &v
	}
	return data, nil
}

// retryBlocked returns why the rip m cannot be retried now, or "" if it can.
func (s *Server) retryBlocked(m *manifest.Manifest) string {
	if s.retry == nil {
		return "Retrying is not available."
	}
	return s.retry.RetryBlocked(m)
}

// --- Confirm ("/confirm/:id") ---------------------------------------------

// confirmViewData is the "/confirm/:id" view model. Manifest is the full
// manifest for fields with no pointer types to worry about (Disc.Type,
// Disc.Device, Identification's non-pointer fields, Output, Candidates,
// Warnings/Errors); the remaining fields resolve the handful of pointer
// fields the template needs into display-safe strings, or wrap Tracks and
// Subtitles the same way (see trackRow/subtitleRow).
type confirmViewData struct {
	CurrentPath string
	Manifest    *manifest.Manifest
	DiscLabel   string
	Candidates  []candidateView
	Confidence  string // formatted percentage, "" if Identification.Confidence is unset
	ConfirmedAt string // formatted timestamp, "" if unset
	// FeatureDuration is the Blu-ray main feature's duration from title info,
	// read before confirmation; "" while unknown.
	FeatureDuration string
	// Locked is true once overrides can no longer take effect
	// (overridesLocked) — see trackRow.Locked/subtitleRow.Locked for why.
	Locked    bool
	Tracks    []trackRow
	Subtitles []subtitleRow
}

type candidateView struct {
	manifest.Candidate
	Details string
	// Overview is a Blu-ray candidate's TMDB synopsis, truncated for display.
	Overview string
}

// maxOverviewRunes bounds a candidate's synopsis on the confirm page.
const maxOverviewRunes = 280

// candidateViews builds the confirm page's candidate list. featureSeconds is
// the disc's main feature duration (Disc.FeatureDurationSeconds), which a
// Blu-ray candidate's runtime is compared against; 0 when unknown.
func candidateViews(candidates []manifest.Candidate, featureSeconds int) []candidateView {
	views := make([]candidateView, len(candidates))
	for i, candidate := range candidates {
		if candidate.TMDBID != 0 {
			views[i] = bluRayCandidateView(candidate, featureSeconds)
			continue
		}
		label := candidate.Label
		if candidate.CatalogNumber != "" {
			label = joinNonEmpty(" ", label, "("+candidate.CatalogNumber+")")
		}
		tracks := ""
		if candidate.TrackCount > 0 {
			unit := "tracks"
			if candidate.TrackCount == 1 {
				unit = "track"
			}
			tracks = fmt.Sprintf("%d %s", candidate.TrackCount, unit)
		}
		barcode := ""
		if candidate.Barcode != "" {
			barcode = "Barcode " + candidate.Barcode
		}
		views[i] = candidateView{
			Candidate: candidate,
			Details: joinNonEmpty(" · ",
				candidate.Date, candidate.Country, candidate.Format,
				tracks, candidate.Status, candidate.Packaging, label,
				barcode),
		}
	}
	return views
}

// bluRayCandidateView is candidateViews for one TMDB candidate: original
// title (when it differs), release date, and runtime with its difference from
// the disc's feature, which is what best tells a remake or same-name title
// apart.
func bluRayCandidateView(c manifest.Candidate, featureSeconds int) candidateView {
	originalTitle := ""
	if c.OriginalTitle != c.Title {
		originalTitle = c.OriginalTitle
	}
	runtime := ""
	if c.RuntimeMinutes > 0 {
		runtime = fmt.Sprintf("%d min", c.RuntimeMinutes)
		if featureSeconds > 0 {
			disc := (featureSeconds + 30) / 60
			switch delta := disc - c.RuntimeMinutes; {
			case delta > 0:
				runtime += fmt.Sprintf(" (disc feature %d min longer)", delta)
			case delta < 0:
				runtime += fmt.Sprintf(" (disc feature %d min shorter)", -delta)
			default:
				runtime += " (matches disc feature)"
			}
		}
	}
	return candidateView{
		Candidate: c,
		Details:   joinNonEmpty(" · ", originalTitle, c.Date, runtime),
		Overview:  truncateRunes(c.Overview, maxOverviewRunes),
	}
}

// truncateRunes shortens s to at most n runes, ending in "…" when cut.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// trackRow is confirm.html's per-track view. manifest.Track carries pointer
// fields (MakeMKVIndex, SizeBytes, AccurateRip) so that a legitimate zero
// value isn't dropped by omitempty; those are awkward and unsafe to
// dereference from html/template directly (a nil *string or *int prints as
// its address, not its value, or its zero value), so they are resolved to
// display strings here instead.
type trackRow struct {
	manifest.Track
	IndexDisplay       string // MakeMKVIndex (BD); "—" if unset
	SizeDisplay        string // human-readable SizeBytes (BD); "—" if unset
	DurationDisplay    string // human-readable DurationSeconds
	AccurateRipDisplay string // "Yes"/"No"/"—" (CD)
	Flagged            bool   // Role == alternate_cut, needs user review
	// ManifestID and Locked travel on the row itself (rather than being
	// read from the page's outer scope in confirm.html) so the "track-row"
	// named template renders identically whether it's part of the full
	// page or rendered standalone as a handleTrackRole response — see
	// confirm.html.
	ManifestID string
	// Locked is true once overrides can no longer take effect
	// (overridesLocked; see "Locking after handoff"), and confirm.html
	// renders the override form as disabled text instead when this is set.
	Locked bool
}

// subtitleRow is confirm.html's per-subtitle view; see trackRow.
type subtitleRow struct {
	manifest.Subtitle
	SizeDisplay         string
	ForcedReasonDisplay string
	ManifestID          string
	Locked              bool
}

func trackRows(tracks []manifest.Track, manifestID string, locked bool) []trackRow {
	rows := make([]trackRow, len(tracks))
	for i, t := range tracks {
		row := trackRow{
			Track:           t,
			DurationDisplay: humanDuration(t.DurationSeconds),
			Flagged:         t.Role == manifest.RoleAlternateCut,
			IndexDisplay:    "—",
			SizeDisplay:     "—",
			ManifestID:      manifestID,
			Locked:          locked,
		}
		if t.MakeMKVIndex != nil {
			row.IndexDisplay = strconv.Itoa(*t.MakeMKVIndex)
		}
		if t.SizeBytes != nil {
			row.SizeDisplay = humanSize(*t.SizeBytes)
		}
		switch {
		case t.AccurateRip == nil:
			row.AccurateRipDisplay = "—"
		case *t.AccurateRip:
			row.AccurateRipDisplay = "Yes"
		default:
			row.AccurateRipDisplay = "No"
		}
		rows[i] = row
	}
	return rows
}

func subtitleRows(subs []manifest.Subtitle, manifestID string, locked bool) []subtitleRow {
	rows := make([]subtitleRow, len(subs))
	for i, sub := range subs {
		rows[i] = subtitleRow{
			Subtitle:            sub,
			SizeDisplay:         humanSize(sub.SizeBytes),
			ForcedReasonDisplay: derefStringOr(sub.ForcedCandidateReason, ""),
			ManifestID:          manifestID,
			Locked:              locked,
		}
	}
	return rows
}

// handleConfirm renders "/confirm/:id" for the manifest with that id, 404ing
// with a rendered error page (not a panic or a blank 500) when it is
// unknown.
func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Error", "Could not read manifests.")
		return
	}

	entry, ok := findManifest(entries, id)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Not Found", fmt.Sprintf("No manifest with id %q.", id))
		return
	}

	s.render(w, http.StatusOK, "confirm.html", s.buildConfirmViewData(r, entry))
}

// buildConfirmViewData builds "/confirm/:id"'s view model for entry. It is
// shared by handleConfirm (GET) and handleConfirmSubmit (POST, #23), which
// re-renders the same page as its HTMX response so the candidate-select and
// manual-search forms' hx-target="body" swap picks up every field a confirm
// can change, not just identification.
func (s *Server) buildConfirmViewData(r *http.Request, entry manifestEntry) confirmViewData {
	m := entry.Manifest
	locked := overridesLocked(m)
	v := confirmViewData{
		CurrentPath: r.URL.Path,
		Manifest:    m,
		DiscLabel:   discLabel(m),
		Candidates:  candidateViews(m.Identification.Candidates, m.Disc.FeatureDurationSeconds),
		Confidence:  formatConfidence(m.Identification.Confidence),
		ConfirmedAt: formatTime(m.Identification.ConfirmedAt),
		Locked:      locked,
		Tracks:      trackRows(m.Tracks, m.ID, locked),
		Subtitles:   subtitleRows(m.Subtitles, m.ID, locked),
	}
	if secs := m.Disc.FeatureDurationSeconds; secs > 0 {
		v.FeatureDuration = humanDuration(secs)
	}
	return v
}

// isLocked reports whether m is in a terminal state (complete, error or
// canceled) — see handleTrackRole's doc comment for why #23 makes overrides
// read-only from that point on.
func isLocked(m *manifest.Manifest) bool {
	switch m.Status {
	case manifest.StatusComplete, manifest.StatusError, manifest.StatusCanceled:
		return true
	}
	return false
}

// overridesLocked reports whether role and forced-subtitle overrides on m
// can no longer take effect (#93): from ripping onward, output file names
// are already fixed by role and processSubtitles already holds the subtitle
// streams it will mux, so an edit would only make the manifest disagree with
// what is on disk. Only identifying and pending_confirmation are open.
func overridesLocked(m *manifest.Manifest) bool {
	switch m.Status {
	case manifest.StatusIdentifying, manifest.StatusPendingConfirmation:
		return false
	}
	return true
}

// --- User actions (#23) ----------------------------------------------------
//
// docs/CLAUDE.md's "Web UI is read-mostly" names five user actions; the
// fourth and fifth, deleting a finished rip and retrying a failed one, are
// under "Delete rip" and "Retry rip" below. The other
// three are implemented by the three handlers below: confirm a disc's
// identification, override a track's role, and manually set a forced
// subtitle. All three write through manifest.Update (the atomic
// read-modify-write in writer.go, one lock per manifest path) and only ever
// set fields — never delete or clear one another step already populated —
// per the manifest's append-only convention.
//
// # Locking after handoff
//
// The ticket flagged an open question: what happens when a user tries to
// override a track's role or a subtitle's forced flag on a rip that is
// already status complete (handed to Radarr) or error? Three options were on
// the table: (a) lock all overrides from that point on — read-only; (b)
// allow the manifest edit but leave the on-disk *.mkv/*.processed.mkv files
// stale relative to it; (c) allow the edit and re-run the affected
// downstream steps (re-mux, re-trigger the Radarr scan) — which has no
// precedent anywhere in this codebase. This implements (a), rejecting with
// 409 rather than silently producing a manifest that disagrees with what's
// on disk (b) or inventing an inverse/rerun pipeline this project has never
// needed before (c). #93 widened the lock from finished rips to every
// status from ripping onward (overridesLocked), since the pipeline fixes
// file names and subtitle streams before the rip finishes. confirm.html
// renders the override controls as disabled text once Locked is set.
//
// Confirming identification itself (handleConfirmSubmit) can only ever apply
// once, since it is what moves a manifest off identifying/pending_confirmation
// in the first place; a repeat POST on a confirmed manifest is a no-op
// regardless of status. A canceled manifest (e.g. disc removed while
// pending) is refused with 409 instead: nothing will ever rip it. error is
// not refused: ripBluRay keeps a rip that is still waiting at error after a
// BDMV read failure.

// msgConfirmCanceled is handleConfirmSubmit's 409 body for a canceled rip.
const msgConfirmCanceled = "This rip was canceled; it can no longer be confirmed."

// errTrackNotFound and errSubtitleNotFound are returned by the mutators
// passed to manifest.Update in handleTrackRole/handleSubtitleForced to
// distinguish "no such index" from a generic write failure, so the HTTP
// handler can answer 404 instead of 500. errManifestLocked is the same for
// the overridesLocked rejection (409) — see "Locking after handoff" above. All
// three are checked with errors.Is because manifest.Update wraps whatever
// its callback returns with fmt.Errorf("...: %w", err).
var (
	errTrackNotFound    = errors.New("no track with that index")
	errSubtitleNotFound = errors.New("no subtitle stream with that index")
	errManifestLocked   = errors.New("overrides are locked")
)

// validRoles is the set handleTrackRole accepts, per docs/MANIFEST.md's
// "Role Values" and the AC — role_skip is a title-selection outcome (a
// track never ripped at all), not something a user assigns after the fact,
// so it is deliberately not in this set.
var validRoles = map[string]bool{
	string(manifest.RoleFeature):      true,
	string(manifest.RoleAlternateCut): true,
	string(manifest.RoleCommentary):   true,
	string(manifest.RoleExtra):        true,
}

// roleReasonUserSet and the forcedReasonUser* constants are the
// role_reason/forced_candidate_reason values handleTrackRole and
// handleSubtitleForced record, marking the field as user-set rather than
// produced by title selection's heuristics or the PGS size-ratio heuristic.
const (
	roleReasonUserSet   = "set by user"
	forcedReasonUserSet = "set by user"
	forcedReasonCleared = "cleared by user"
	confirmedByUser     = "user"
)

// handleConfirmSubmit handles "POST /confirm/:id" — the one hard gate in
// the pipeline. It accepts either a ranked candidate the user selected
// (tmdb_id for a Blu-ray, mb_release_id for a CD — the hidden fields
// confirm.html's candidate-select form posts) or a manually typed search
// result (the "query" field confirm.html's manual-search form posts), and
// on success writes identification.tmdb_id/mb_release_id, title (or
// artist/album for a CD), year, confirmed: true, confirmed_at and
// confirmed_by: "user" — unblocking the rip by moving status from
// identifying or pending_confirmation to ripping.
//
// # The manual-search "query" field
//
// There is no TMDB/MusicBrainz search wired into this package (that would
// be new scope — nothing here calls out to either API), so "query" is not
// a live search: it is taken as the identification directly, exactly as
// confirm.html's placeholder text ("Title, or artist / album") describes.
// For a Blu-ray, the whole string becomes Identification.Title. For a CD,
// splitArtistAlbumQuery splits it on "/" into artist and album, or — with
// no "/" — treats the whole string as the album. No tmdb_id/mb_release_id
// is set from a manual query, since none was looked up; only the candidate-
// select path populates those. This is a judgment call flagged in the PR
// description, not something docs/MANIFEST.md or the issue spells out.
//
// # Idempotency
//
// A manifest that is already confirmed makes this a no-op — the AC
// requires this so a duplicate submit (e.g. a slow request retried by the
// browser) can't restart or relabel an already-confirmed rip. The check is
// repeated inside the manifest.Update callback (not just before it) so a
// concurrent confirm can't race past it between the outer check and the
// write.
func (s *Server) handleConfirmSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	entry, ok := findManifest(entries, id)
	if !ok {
		http.Error(w, fmt.Sprintf("no manifest with id %q", id), http.StatusNotFound)
		return
	}
	m := entry.Manifest

	if m.Identification.Confirmed {
		s.render(w, http.StatusOK, "confirm.html", s.buildConfirmViewData(r, entry))
		return
	}
	if m.Status == manifest.StatusCanceled {
		http.Error(w, msgConfirmCanceled, http.StatusConflict)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return
	}

	var mutate func(*manifest.Manifest)
	if m.Disc.Type == manifest.DiscTypeCD {
		mutate, err = buildCDConfirmMutation(r, m)
	} else {
		mutate, err = buildBluRayConfirmMutation(r, m)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	err = manifest.Update(entry.Path, func(mm *manifest.Manifest) error {
		if mm.Identification.Confirmed {
			return nil // became confirmed concurrently; no-op
		}
		if mm.Status == manifest.StatusCanceled {
			return errManifestLocked // canceled concurrently
		}
		mutate(mm)
		mm.Identification.Confirmed = true
		now := time.Now().UTC()
		mm.Identification.ConfirmedAt = &now
		mm.Identification.ConfirmedBy = confirmedByUser
		// identifying too: a confirm can land (by URL, or from a page left
		// open) before the pipeline has recorded candidates.
		if mm.Status == manifest.StatusPendingConfirmation || mm.Status == manifest.StatusIdentifying {
			mm.Status = manifest.StatusRipping
		}
		return nil
	})
	if errors.Is(err, errManifestLocked) {
		http.Error(w, msgConfirmCanceled, http.StatusConflict)
		return
	}
	if err != nil {
		s.log.Error("updating manifest", "path", entry.Path, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	updated, err := manifest.Read(entry.Path)
	if err != nil {
		s.log.Error("reloading manifest", "path", entry.Path, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, http.StatusOK, "confirm.html", s.buildConfirmViewData(r, manifestEntry{Manifest: updated, Path: entry.Path}))
}

// buildBluRayConfirmMutation validates a Blu-ray confirm POST's form values
// against m's own candidate list and returns a mutator applying the result,
// or an error describing what was wrong with the request (for a 400). It
// does not itself touch m; the returned mutator is applied later, inside
// manifest.Update, to the freshly-read manifest.
func buildBluRayConfirmMutation(r *http.Request, m *manifest.Manifest) (func(*manifest.Manifest), error) {
	if tmdbStr := strings.TrimSpace(r.FormValue("tmdb_id")); tmdbStr != "" {
		tmdbID, err := strconv.Atoi(tmdbStr)
		if err != nil {
			return nil, fmt.Errorf("invalid tmdb_id %q", tmdbStr)
		}
		var chosen *manifest.Candidate
		for i := range m.Identification.Candidates {
			if m.Identification.Candidates[i].TMDBID == tmdbID {
				chosen = &m.Identification.Candidates[i]
				break
			}
		}
		if chosen == nil {
			return nil, fmt.Errorf("tmdb_id %d is not among this disc's candidates", tmdbID)
		}
		c := *chosen
		return func(mm *manifest.Manifest) {
			tmdbID := c.TMDBID
			mm.Identification.TMDBID = &tmdbID
			mm.Identification.Title = c.Title
			mm.Identification.Year = c.Year
			mm.Identification.CoverArtURL = c.CoverArtURL
		}, nil
	}
	if query := strings.TrimSpace(r.FormValue("query")); query != "" {
		return func(mm *manifest.Manifest) {
			mm.Identification.Title = query
		}, nil
	}
	return nil, errors.New("must select a candidate or enter a search query")
}

// buildCDConfirmMutation is buildBluRayConfirmMutation for a CD manifest —
// see its doc comment and handleConfirmSubmit's for the manual-query
// behavior.
func buildCDConfirmMutation(r *http.Request, m *manifest.Manifest) (func(*manifest.Manifest), error) {
	if mbID := strings.TrimSpace(r.FormValue("mb_release_id")); mbID != "" {
		var chosen *manifest.Candidate
		for i := range m.Identification.Candidates {
			if m.Identification.Candidates[i].MBReleaseID == mbID {
				chosen = &m.Identification.Candidates[i]
				break
			}
		}
		if chosen == nil {
			return nil, fmt.Errorf("mb_release_id %q is not among this disc's candidates", mbID)
		}
		c := *chosen
		return func(mm *manifest.Manifest) {
			mm.Identification.MBReleaseID = c.MBReleaseID
			mm.Identification.MBReleaseGroupID = c.MBReleaseGroupID
			mm.Identification.Artist = c.Artist
			mm.Identification.Album = c.Album
			mm.Identification.Year = c.Year
			mm.Identification.CoverArtURL = c.CoverArtURL
		}, nil
	}
	if query := strings.TrimSpace(r.FormValue("query")); query != "" {
		artist, album := splitArtistAlbumQuery(query)
		return func(mm *manifest.Manifest) {
			if artist != "" {
				mm.Identification.Artist = artist
			}
			mm.Identification.Album = album
		}, nil
	}
	return nil, errors.New("must select a candidate or enter a search query")
}

// splitArtistAlbumQuery splits a manual-search query on "/" into artist and
// album, matching confirm.html's placeholder text ("Title, or artist /
// album"). With no "/" the whole string is taken as the album alone —
// there's no reliable way to guess artist vs. album from one bare string,
// and album is what manifest.Dir/name key the CD's output path on.
func splitArtistAlbumQuery(query string) (artist, album string) {
	if i := strings.Index(query, "/"); i >= 0 {
		return strings.TrimSpace(query[:i]), strings.TrimSpace(query[i+1:])
	}
	return "", query
}

// handleTrackRole handles "POST /api/tracks/:id/:index/role" —
// confirm.html's per-track role-override form, which selects one of the
// four Role values a user can assign (RoleSkip is excluded; see
// validRoles) and posts it as the "role" field. :index is the track's
// makemkv_index (confirm.html's IndexDisplay), not its position in the
// Tracks slice. On success it writes Track.Role and marks Track.RoleReason
// as user-set, then returns just that row's "track-row" fragment — the
// hx-swap="outerHTML" response confirm.html's hx-target="closest tr" swaps
// in — rather than the whole page the way handleConfirmSubmit does; a
// role change only ever affects its own row.
//
// See "Locking after handoff" above for why this 409s once overridesLocked(m).
func (s *Server) handleTrackRole(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	entry, ok := findManifest(entries, id)
	if !ok {
		http.Error(w, fmt.Sprintf("no manifest with id %q", id), http.StatusNotFound)
		return
	}
	m := entry.Manifest

	if m.Disc.Type != manifest.DiscTypeBluRay {
		http.Error(w, "role override only applies to Blu-ray tracks", http.StatusBadRequest)
		return
	}

	indexStr := r.PathValue("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid track index %q", indexStr), http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return
	}
	role := r.FormValue("role")
	if !validRoles[role] {
		http.Error(w, fmt.Sprintf("invalid role %q: must be one of feature, alternate_cut, commentary, extra", role), http.StatusBadRequest)
		return
	}

	var result trackRow
	err = manifest.Update(entry.Path, func(mm *manifest.Manifest) error {
		if overridesLocked(mm) {
			return errManifestLocked
		}
		for i := range mm.Tracks {
			if mm.Tracks[i].MakeMKVIndex != nil && *mm.Tracks[i].MakeMKVIndex == index {
				mm.Tracks[i].Role = manifest.Role(role)
				mm.Tracks[i].RoleReason = roleReasonUserSet
				result = trackRows([]manifest.Track{mm.Tracks[i]}, mm.ID, false)[0]
				return nil
			}
		}
		return errTrackNotFound
	})
	switch {
	case errors.Is(err, errManifestLocked):
		http.Error(w, "cannot change role: this rip has already started, so it would not change the output", http.StatusConflict)
		return
	case errors.Is(err, errTrackNotFound):
		http.Error(w, fmt.Sprintf("no track with index %d", index), http.StatusNotFound)
		return
	case err != nil:
		s.log.Error("updating manifest", "path", entry.Path, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages["confirm.html"].ExecuteTemplate(w, "track-row", result); err != nil {
		s.log.Error("rendering template", "template", "track-row", "err", err)
	}
}

// handleSubtitleForced handles "POST /api/subtitles/:id/:stream_index/forced"
// — confirm.html's per-subtitle forced-flag toggle, which posts "forced" as
// the literal string "true" or "false" (confirm.html always sends the
// opposite of the subtitle's current ForcedCandidate value, i.e. it's a
// toggle button, not a form the user fills in). :stream_index is
// Subtitle.StreamIndex. On success it sets ForcedCandidate and records a
// user-set ForcedCandidateReason (a distinct reason for setting vs.
// clearing, so it's clear from the manifest alone which happened), then
// returns just that row's "subtitle-row" fragment — see handleTrackRole's
// doc comment, which this mirrors.
//
// See "Locking after handoff" above for why this 409s once overridesLocked(m).
func (s *Server) handleSubtitleForced(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	entry, ok := findManifest(entries, id)
	if !ok {
		http.Error(w, fmt.Sprintf("no manifest with id %q", id), http.StatusNotFound)
		return
	}
	m := entry.Manifest

	if m.Disc.Type != manifest.DiscTypeBluRay {
		http.Error(w, "forced-subtitle override only applies to Blu-ray subtitles", http.StatusBadRequest)
		return
	}

	streamIndexStr := r.PathValue("stream_index")
	streamIndex, err := strconv.Atoi(streamIndexStr)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid stream index %q", streamIndexStr), http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return
	}
	var forced bool
	switch r.FormValue("forced") {
	case "true":
		forced = true
	case "false":
		forced = false
	default:
		http.Error(w, fmt.Sprintf("invalid forced value %q: must be true or false", r.FormValue("forced")), http.StatusBadRequest)
		return
	}

	var result subtitleRow
	err = manifest.Update(entry.Path, func(mm *manifest.Manifest) error {
		if overridesLocked(mm) {
			return errManifestLocked
		}
		for i := range mm.Subtitles {
			if mm.Subtitles[i].StreamIndex == streamIndex {
				reason := forcedReasonCleared
				if forced {
					reason = forcedReasonUserSet
				}
				mm.Subtitles[i].ForcedCandidate = forced
				mm.Subtitles[i].ForcedCandidateReason = &reason
				result = subtitleRows([]manifest.Subtitle{mm.Subtitles[i]}, mm.ID, false)[0]
				return nil
			}
		}
		return errSubtitleNotFound
	})
	switch {
	case errors.Is(err, errManifestLocked):
		http.Error(w, "cannot change forced subtitle: this rip has already started, so it would not change the output", http.StatusConflict)
		return
	case errors.Is(err, errSubtitleNotFound):
		http.Error(w, fmt.Sprintf("no subtitle stream with index %d", streamIndex), http.StatusNotFound)
		return
	case err != nil:
		s.log.Error("updating manifest", "path", entry.Path, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages["confirm.html"].ExecuteTemplate(w, "subtitle-row", result); err != nil {
		s.log.Error("rendering template", "template", "subtitle-row", "err", err)
	}
}

// --- History ("/history") -------------------------------------------------

// historyViewData is the "/history" view model.
type historyViewData struct {
	CurrentPath string
	Rows        []historyRow
	Truncated   bool
	Limit       int
}

// historyRow is one row of the history table — a completed or errored
// manifest, with its pointer fields resolved the same way trackRow and
// subtitleRow do.
type historyRow struct {
	ID                    string
	DiscType              string
	Title                 string // "Title (Year)" for BD, "Artist — Album (Year)" for CD
	CoverArt              string // CD cover or Blu-ray poster thumbnail URL; "" if none
	DetectedAtShort       string // history table column; detail page shows full RFC3339
	RippedAtDisplay       string
	Status                string
	Warnings              []string
	Errors                []string
	OutputPath            string
	MainFeature           string
	ProcessedFeature      string
	HasRadarr             bool
	RadarrAdded           bool
	RadarrImportTriggered bool
}

func historyRows(entries []manifestEntry) []historyRow {
	rows := make([]historyRow, len(entries))
	for i, e := range entries {
		m := e.Manifest
		row := historyRow{
			ID:               m.ID,
			DiscType:         string(m.Disc.Type),
			Status:           string(m.Status),
			DetectedAtShort:  formatTimeShort(m.DetectedAt),
			RippedAtDisplay:  formatTimeValue(m.RippedAt),
			Warnings:         m.Warnings,
			Errors:           m.Errors,
			OutputPath:       m.Output.Path,
			MainFeature:      m.Output.MainFeature,
			ProcessedFeature: m.Output.ProcessedFeature,
			Title:            historyTitle(m),
			CoverArt:         m.Identification.CoverArtURL,
		}
		if m.Disc.Type != manifest.DiscTypeCD && m.Radarr != nil {
			row.HasRadarr = true
			row.RadarrAdded = m.Radarr.Added
			row.RadarrImportTriggered = m.Radarr.ImportTriggered
		}
		rows[i] = row
	}
	return rows
}

// historyTitle is a rip's display title: "Title (Year)" for BD, "Artist —
// Album (Year)" for CD. A rip that failed before identification has neither,
// so it falls back to the disc label, then a placeholder — the title is the
// row's link to its detail page and must never render empty.
func historyTitle(m *manifest.Manifest) string {
	var title string
	if m.Disc.Type == manifest.DiscTypeCD {
		title = joinNonEmpty(" — ", m.Identification.Artist, m.Identification.Album)
	} else {
		title = m.Identification.Title
	}
	if title == "" {
		return derefStringOr(m.Disc.Label, "Unidentified disc")
	}
	if m.Identification.Year > 0 {
		title = fmt.Sprintf("%s (%d)", title, m.Identification.Year)
	}
	return title
}

// historyDetailViewData is the "/history/:id" view model: the rip's
// metadata, its full log and its raw manifest.
type historyDetailViewData struct {
	CurrentPath string
	historyRow
	Manifest     *manifest.Manifest
	DetectedAt   string
	ManifestPath string
	ManifestJSON string
	// Log is the rip's log file (manifest.LogPath); HasLog is false when the
	// rip predates per-rip logs or the file could not be read.
	Log    string
	HasLog bool
	// RetryBlocked, for an errored rip, is why it cannot be retried now; ""
	// if it can (#91).
	RetryBlocked string
	// Replaces, for an errored rip, is set when an existing rip at its
	// location stopped it, so it must be replaced, not retried (#77).
	Replaces bool
}

// handleHistoryDetail renders "/history/:id" for any manifest (not only
// finished ones, so a link to an in-flight rip still works), 404ing with a
// rendered error page when the id is unknown.
func (s *Server) handleHistoryDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Error", "Could not read manifests.")
		return
	}
	entry, ok := findManifest(entries, id)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Not Found", fmt.Sprintf("No manifest with id %q.", id))
		return
	}

	data := historyDetailViewData{
		CurrentPath:  r.URL.Path,
		historyRow:   historyRows([]manifestEntry{entry})[0],
		Manifest:     entry.Manifest,
		DetectedAt:   formatTimeValue(entry.Manifest.DetectedAt),
		ManifestPath: entry.Path,
	}
	if raw, err := os.ReadFile(entry.Path); err == nil {
		data.ManifestJSON = string(raw)
	} else {
		s.log.Warn("reading manifest for detail page", "path", entry.Path, "err", err)
	}
	if logData, err := os.ReadFile(manifest.LogPath(entry.Path)); err == nil {
		data.Log, data.HasLog = string(logData), true
	} else if !os.IsNotExist(err) {
		s.log.Warn("reading rip log", "path", manifest.LogPath(entry.Path), "err", err)
	}
	if entry.Manifest.Status == manifest.StatusError {
		data.RetryBlocked = s.retryBlocked(entry.Manifest)
		data.Replaces = s.retry != nil && s.retry.Replaces(entry.Manifest)
	}
	s.render(w, http.StatusOK, "history_detail.html", data)
}

// --- Retry rip ("POST /history/:id/retry") ----------------------------------

// handleRetry queues an errored rip to be re-run for the disc still in the
// drive (#91), reusing its identification, and answers 200 with HX-Redirect
// to the queue. The daemon (Options.Retrier) decides whether it can be;
// refusals are plain-text 409s, which the page shows inline.
func (s *Server) handleRetry(w http.ResponseWriter, r *http.Request) {
	s.queueRetry(w, r, false)
}

// handleReplace ("POST /history/:id/replace") is handleRetry for an errored
// rip stopped by an existing rip at its location: the daemon deletes that
// rip, keeping its manifest and log for audit, and rips in its place (#77).
func (s *Server) handleReplace(w http.ResponseWriter, r *http.Request) {
	s.queueRetry(w, r, true)
}

func (s *Server) queueRetry(w http.ResponseWriter, r *http.Request, replace bool) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		http.Error(w, "Could not read manifests.", http.StatusInternalServerError)
		return
	}
	entry, ok := findManifest(entries, id)
	if !ok {
		http.Error(w, fmt.Sprintf("No manifest with id %q.", id), http.StatusNotFound)
		return
	}
	if reason := s.retryBlocked(entry.Manifest); reason != "" {
		http.Error(w, reason, http.StatusConflict)
		return
	}
	queue := s.retry.Retry
	if replace {
		queue = s.retry.Replace
	}
	if err := queue(entry.Manifest, entry.Path); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.log.Info("queued rip retry", "id", id, "replace", replace)
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

// --- Delete rip ("DELETE /history/:id") -------------------------------------
//
// The fourth user action (see docs/CLAUDE.md): permanently remove a finished
// rip's directory — manifest, rip log, media, extras, processed MKVs — so a
// re-rip of the same disc is no longer refused by the daemon's relocate
// (#77). GET /history/:id/delete_confirmation renders a confirmation page
// listing what will go; only the DELETE sent from that page deletes.
//
// Safety rules, enforced by ripTarget, lookupDeletable and handleDelete:
//   - the directory is never taken from the request: it is the directory
//     holding a manifest loadManifests found under a configured output root,
//     matched by id;
//   - after resolving symlinks it must lie strictly inside a configured root
//     and must not be or contain any configured root;
//   - it must not hold any other *.manifest.json (parseable or not);
//   - the rip must be complete, error or canceled (isLocked), else 409;
//   - the daemon must not be processing a disc — a manifest can read error
//     while its pipeline is still writing — else 409. handleDelete holds the
//     daemon's disc mutex (Options.DiscMu) for the whole deletion, so no
//     disc can start meanwhile;
//   - every check above is re-run under the manifest's write lock
//     immediately before removal;
//   - the manifest is removed last, so a partial failure leaves the rip
//     listed and the delete can be retried.

const msgDiscBusy = "A disc is being processed; wait for it to finish before deleting a rip."

var (
	errRipActive   = errors.New("rip is still in progress")
	errRipReplaced = errors.New("manifest now belongs to a different rip")
	errRipDeleted  = errors.New("rip deleted") // aborts manifest.Update's write-back
)

// ripTarget is a rip directory vetted for deletion.
type ripTarget struct {
	Dir      string // symlink-resolved rip directory
	Root     string // symlink-resolved output root Dir lies in
	Manifest string // the manifest's path inside Dir
	Files    int
	Size     int64
}

// ripTarget vets the directory holding entry's manifest for deletion,
// returning an error explaining why it is not safe to delete.
func (s *Server) ripTarget(entry manifestEntry) (ripTarget, error) {
	realDir, err := filepath.EvalSymlinks(filepath.Dir(entry.Path))
	if err != nil {
		return ripTarget{}, fmt.Errorf("resolving %s: %w", filepath.Dir(entry.Path), err)
	}
	t := ripTarget{Dir: realDir, Manifest: filepath.Join(realDir, filepath.Base(entry.Path))}
	for _, r := range []string{s.cfg.Output.Movies, s.cfg.Output.Music} {
		if r == "" {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue
		}
		if isWithin(realDir, realRoot) {
			return ripTarget{}, fmt.Errorf("%s is or contains the output root %s", realDir, r)
		}
		// With nested roots keep the deepest, so pruning emptied parents
		// in handleDelete never removes an inner root.
		if isWithin(realRoot, realDir) && len(realRoot) > len(t.Root) {
			t.Root = realRoot
		}
	}
	if t.Root == "" {
		return ripTarget{}, fmt.Errorf("%s is not inside a configured output root", realDir)
	}
	err = filepath.WalkDir(realDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if p != t.Manifest && strings.HasSuffix(d.Name(), ".manifest.json") {
			return fmt.Errorf("%s also holds another rip's manifest %s", realDir, p)
		}
		t.Files++
		if info, ierr := d.Info(); ierr == nil {
			t.Size += info.Size()
		}
		return nil
	})
	if err != nil {
		return ripTarget{}, err
	}
	return t, nil
}

// isWithin reports whether p is base or lies beneath it, lexically.
func isWithin(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// deleteViewData is delete_confirmation.html's view model.
type deleteViewData struct {
	CurrentPath string
	ID          string
	Title       string
	Dir         string
	FileCount   int
	Size        string
}

// lookupDeletable loads id's manifest and vets its rip directory. On any
// failure it calls fail with the response status and message and returns
// ok=false.
func (s *Server) lookupDeletable(r *http.Request, fail func(status int, msg string)) (manifestEntry, ripTarget, bool) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		fail(http.StatusInternalServerError, "Could not read manifests.")
		return manifestEntry{}, ripTarget{}, false
	}
	entry, found := findManifest(entries, id)
	if !found {
		fail(http.StatusNotFound, fmt.Sprintf("No manifest with id %q.", id))
		return manifestEntry{}, ripTarget{}, false
	}
	if !isLocked(entry.Manifest) {
		fail(http.StatusConflict, fmt.Sprintf("This rip is still %s; only finished rips can be deleted.", entry.Manifest.Status))
		return manifestEntry{}, ripTarget{}, false
	}
	target, err := s.ripTarget(entry)
	if err != nil {
		s.log.Warn("refusing to delete rip", "id", id, "err", err)
		fail(http.StatusForbidden, "Refusing to delete: "+err.Error())
		return manifestEntry{}, ripTarget{}, false
	}
	return entry, target, true
}

// handleDeleteConfirm renders "GET /history/:id/delete_confirmation": the
// warning page showing the directory and how many files / bytes deleting it
// removes. Failures render as a full error page.
func (s *Server) handleDeleteConfirm(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) {
		s.renderError(w, r, status, http.StatusText(status), msg)
	}
	if !s.disc.TryLock() {
		fail(http.StatusConflict, msgDiscBusy)
		return
	}
	s.disc.Unlock()
	entry, target, ok := s.lookupDeletable(r, fail)
	if !ok {
		return
	}
	s.render(w, http.StatusOK, "delete_confirmation.html", deleteViewData{
		CurrentPath: r.URL.Path,
		ID:          entry.Manifest.ID,
		Title:       historyTitle(entry.Manifest),
		Dir:         target.Dir,
		FileCount:   target.Files,
		Size:        humanSize(target.Size),
	})
}

// handleDelete handles "DELETE /history/:id" — sent by
// delete_confirmation.html's hx-delete button: removes the rip directory,
// prunes parent directories it leaves empty (a CD's artist directory) up to
// but excluding the output root, and answers 200 with HX-Redirect to
// /history. Errors are plain text (like the other write handlers), which
// the page shows inline.
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	// Hold the daemon's disc mutex for the whole deletion, so no disc can
	// start processing until it is done.
	if !s.disc.TryLock() {
		http.Error(w, msgDiscBusy, http.StatusConflict)
		return
	}
	defer s.disc.Unlock()

	entry, target, ok := s.lookupDeletable(r, func(status int, msg string) {
		http.Error(w, msg, status)
	})
	if !ok {
		return
	}
	// Delete under the manifest's write lock, re-running every check there;
	// the mutator always errors so Update never writes the manifest back.
	err := manifest.Update(entry.Path, func(mm *manifest.Manifest) error {
		switch {
		case mm.ID != entry.Manifest.ID:
			return errRipReplaced
		case !isLocked(mm):
			return errRipActive
		}
		again, err := s.ripTarget(entry)
		if err != nil {
			return fmt.Errorf("%w: %v", errRipReplaced, err)
		}
		if again.Dir != target.Dir {
			return errRipReplaced
		}
		return removeRipDir(s, again)
	})
	switch {
	case errors.Is(err, errRipDeleted):
	case errors.Is(err, errRipActive), errors.Is(err, errRipReplaced):
		http.Error(w, "This rip changed meanwhile ("+err.Error()+"); it was not deleted.", http.StatusConflict)
		return
	default:
		s.log.Error("deleting rip", "dir", target.Dir, "err", err)
		http.Error(w, "Could not delete the rip directory: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("deleted rip", "id", entry.Manifest.ID, "dir", target.Dir)

	// os.Remove fails on a non-empty directory, which ends the walk.
	for p := filepath.Dir(target.Dir); p != target.Root && isWithin(target.Root, p); p = filepath.Dir(p) {
		if os.Remove(p) != nil {
			break
		}
	}
	w.Header().Set("HX-Redirect", "/history")
	w.WriteHeader(http.StatusOK)
}

// removeRipDir deletes everything in t.Dir except the manifest, then the
// manifest, then t.Dir itself, returning errRipDeleted on success. Keeping
// the manifest until last means a partial failure (a busy or unwritable
// file) leaves the rip listed, so the delete can be retried from the UI.
// Once the manifest is gone the rip is deleted; failing to remove the then
// (normally) empty t.Dir is only logged — a manifest-less directory no
// longer blocks a re-rip.
func removeRipDir(s *Server, t ripTarget) error {
	children, err := os.ReadDir(t.Dir)
	if err != nil {
		return err
	}
	for _, c := range children {
		if p := filepath.Join(t.Dir, c.Name()); p != t.Manifest {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(t.Manifest); err != nil {
		return err
	}
	if err := os.Remove(t.Dir); err != nil {
		s.log.Warn("rip deleted but its directory remains", "dir", t.Dir, "err", err)
	}
	return errRipDeleted
}

// historyTime is the timestamp history.html sorts by. RippedAt is usually
// what "newest first" means, but a rip that errored before ripping ever
// started (e.g. identification failed) leaves RippedAt zero, so DetectedAt
// is the fallback — an errored disc should still show up near the top of
// the list it belongs in, not sort to the very end as if it were ancient.
func historyTime(m *manifest.Manifest) time.Time {
	if !m.RippedAt.IsZero() {
		return m.RippedAt
	}
	return m.DetectedAt
}

// handleHistory renders "/history": every finished (isLocked) manifest,
// newest first, capped at historyLimit.
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Error", "Could not read manifests.")
		return
	}

	var finished []manifestEntry
	for _, e := range entries {
		switch e.Manifest.Status {
		case manifest.StatusComplete, manifest.StatusError, manifest.StatusCanceled:
			finished = append(finished, e)
		}
	}
	sort.Slice(finished, func(i, j int) bool {
		return historyTime(finished[i].Manifest).After(historyTime(finished[j].Manifest))
	})

	truncated := len(finished) > historyLimit
	if truncated {
		finished = finished[:historyLimit]
	}

	data := historyViewData{
		CurrentPath: r.URL.Path,
		Rows:        historyRows(finished),
		Truncated:   truncated,
		Limit:       historyLimit,
	}
	s.render(w, http.StatusOK, "history.html", data)
}

// --- display formatting helpers -------------------------------------------

func derefStringOr(p *string, fallback string) string {
	if p == nil {
		return fallback
	}
	return *p
}

func formatConfidence(p *float64) string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("%.0f%%", *p*100)
}

func formatTime(p *time.Time) string {
	if p == nil || p.IsZero() {
		return ""
	}
	return p.Format(time.RFC3339)
}

func formatTimeValue(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Format(time.RFC3339)
}

// formatTimeShort is a compact local-time form for table columns.
func formatTimeShort(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04")
}

// humanSize renders b as a binary-prefixed size (KiB/MiB/...), matching the
// convention set by docs/MANIFEST.md's size_bytes fields.
func humanSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// humanDuration renders a duration_seconds value the way a person reads it
// ("1h47m0s") rather than as raw seconds.
func humanDuration(seconds int) string {
	return (time.Duration(seconds) * time.Second).String()
}

// joinNonEmpty joins non-empty parts with sep, so "Artist — Album" degrades
// to just "Album" (or "") when identification is incomplete instead of
// showing a stray separator.
func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

// --- Cancel rip ("POST /cancel/:id") ----------------------------------------

// handleCancel handles "POST /cancel/:id" — sent by queue.html's Cancel
// button after a confirmation dialog: cancels the in-progress rip (killing
// makemkvcon/whipper) via Options.CancelRip. The daemon then marks the
// manifest canceled and the queue's polling picks that up; this answers 200
// with HX-Redirect to the queue, or 409 if id is not the rip in progress or
// is past ripping (see cancelActive).
func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.cancelRip == nil || !s.cancelRip(id) {
		http.Error(w, "This rip is not in progress, or has already been read from the disc; nothing was canceled.", http.StatusConflict)
		return
	}
	s.log.Info("rip cancel requested", "id", id)
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}
