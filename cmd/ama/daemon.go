package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/bluray"
	"github.com/sarumont/ama/internal/cd"
	"github.com/sarumont/ama/internal/disc"
	"github.com/sarumont/ama/internal/identify"
	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/musicbrainz"
	"github.com/sarumont/ama/internal/radarr"
	"github.com/sarumont/ama/internal/subtitle"
	"github.com/sarumont/ama/internal/web"
)

// httpTimeout bounds every outbound HTTP call the daemon makes directly
// (TMDB, MusicBrainz, Radarr, Sonarr) — long enough for a slow connection,
// short enough that a stuck upstream cannot wedge the one-disc-at-a-time
// pipeline indefinitely.
const httpTimeout = 30 * time.Second

// staleAfterNotReady selects disc.New's own default tolerance for
// consecutive not-ready polls before it emits DriveStalled. There is no
// config knob for this (docs/CONFIG.md documents disc.poll_interval only).
const staleAfterNotReady = 0

// userAgent identifies AMA to MusicBrainz, whose API usage policy requires a
// descriptive User-Agent naming the application, a version, and a contact
// URL.
var userAgent = "ama/" + manifest.Version + " ( https://github.com/sarumont/ama )"

// daemon holds every long-lived client the rip pipeline drives, built once
// at startup from cfg. Only run (the pipeline loop) and the HTTP/disc
// goroutines it starts touch these concurrently; each client is either
// stateless per call or, like manifest.Update, safe for concurrent use on
// its own.
type daemon struct {
	cfg *config.Config
	log *slog.Logger
	// ripLog tees log into the active rip's log file; see startRipLog.
	ripLog *ripLog
	// replay is an event waitForConfirmation consumed but left for
	// runPipeline to handle. Pipeline goroutine only.
	replay *disc.Event
	// keepDisc is set by a ripper whose rip stopped because a rip of the disc
	// already exists (errRipExists), so ripDisc leaves the disc in the drive
	// for a Replace (#77). Pipeline goroutine only.
	keepDisc bool
	// disc is held while handleDisc processes a disc and is shared with the
	// web server, which TryLocks it for the whole of a rip deletion: a
	// manifest can read status error while its pipeline is still writing
	// files (recordError does not stop the rip), so the two must not overlap.
	disc *sync.Mutex
	// active is the rip in progress, if any; see cancelActive.
	activeMu sync.Mutex
	active   *activeRip

	// driveRip is the ID of the manifest the disc now in the drive last went
	// through: set when handleDisc finishes, cleared on DiscRemoved. It is
	// how a retry (#91) knows an errored rip's disc is still there.
	driveMu  sync.Mutex
	driveRip string
	// retry carries the web UI's retry requests to the pipeline loop, so a
	// retry runs there like an insertion, never beside one.
	retry chan retryOf

	web      *web.Server
	detector *disc.Detector
	// eject opens the drive tray: detector.Eject, or a fake in tests.
	eject func(context.Context) error

	bluray            *bluray.Client
	cd                *cd.Client
	tmdb              *identify.Client
	subtitleAnalyzer  *subtitle.Analyzer
	subtitleConverter *subtitle.Converter
	subtitleMuxer     *subtitle.Muxer
	// radarr is nil unless cfg.Radarr.Enabled. Sonarr is not constructed
	// here: TV/Sonarr integration is out of scope for v1 (docs/CLAUDE.md,
	// "Out of Scope"), and nothing in this package drives it, so a *Sonarr
	// client with nothing to call would be dead weight. config.Sonarr is
	// still validated the same way as config.Radarr, so the config surface
	// stays ready for when that work lands.
	radarr *radarr.Radarr

	// statFS reads a path's free space before a rip; nil means statFS.
	statFS func(path string) (free uint64, err error)

	// disabled maps a disc kind whose tooling checkTools found missing to
	// why; handleDisc rejects such discs instead of ripping them. Written
	// once by checkTools before run starts, read-only afterwards.
	disabled map[disc.DiscKind]error
}

// newDaemon constructs every client from cfg but starts nothing — Start
// happens in run, once, so a construction failure (e.g. a bad web.Options)
// is reported before anything is listening or polling.
func newDaemon(cfg *config.Config, log *slog.Logger) (*daemon, error) {
	// The web server keeps the plain logger: it logs every request, and the
	// queue page's HTMX status polling would otherwise flood a rip's log.
	webLog := log

	// Every client below logs through this wrapped logger, so their output
	// lands in the active rip's log file too.
	rl := &ripLog{}
	log = slog.New(rl.handler(log.Handler()))

	httpClient := &http.Client{Timeout: httpTimeout}

	blurayClient := bluray.NewClient(cfg.MakeMKV.MinTrackDuration)
	blurayClient.Log = log

	mb := musicbrainz.New(userAgent, httpClient, "")
	cdClient := cd.NewClient(mb)
	cdClient.Log = log
	cdClient.ReadOffsets = cfg.Disc.ReadOffsets
	if _, ok := cfg.Disc.ReadOffsets[cfg.Disc.Device]; !ok {
		log.Warn("no read offset configured for drive; CD rips will fail until disc.read_offsets has an entry for it",
			"device", cfg.Disc.Device)
	}

	d := &daemon{
		cfg:              cfg,
		disc:             new(sync.Mutex),
		retry:            make(chan retryOf, 1),
		log:              log,
		ripLog:           rl,
		detector:         disc.New(cfg.Disc.Device, time.Duration(cfg.Disc.PollInterval)*time.Second, nil, staleAfterNotReady),
		bluray:           blurayClient,
		cd:               cdClient,
		tmdb:             identify.New(cfg.TMDB.APIKey, httpClient, ""),
		subtitleAnalyzer: &subtitle.Analyzer{Log: log},
		subtitleConverter: &subtitle.Converter{
			TempDir:   cfg.Output.Temp,
			Languages: cfg.Subtitle.OCRLanguages,
			Log:       log,
		},
		subtitleMuxer: &subtitle.Muxer{Log: log},
	}
	d.eject = d.detector.Eject
	if cfg.Radarr.Enabled {
		d.radarr = radarr.NewRadarr(cfg.Radarr, httpClient)
	}
	webServer, err := web.New(web.Options{Config: cfg, Logger: webLog, DiscMu: d.disc, Retrier: d, CancelRip: d.cancelActive})
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}
	d.web = webServer
	return d, nil
}

// toolProbeTimeout bounds each of checkTools' external tool probes, so a
// tool that hangs on --version cannot stall startup indefinitely.
const toolProbeTimeout = 15 * time.Second

// checkTools validates everything that can be checked once at startup
// instead of failing mid-rip. Config errors are fatal: the MakeMKV license
// key is written to its settings file (only if configured — a CD-only
// deployment never needs one) and the configured OCR languages must all be
// bundled in the image. Missing external tools are not: each disc kind whose
// tooling is unusable is disabled (see d.disabled), logged once, and shown
// as a web UI banner, so e.g. a CD-only deployment without makemkvcon keeps
// working.
//
// Blu-ray needs makemkvcon (off PATH in the image until the MakeMKV EULA is
// accepted, see docker-entrypoint.sh) plus the subtitle tools ffprobe,
// ffmpeg, pgsrip and mkvmerge; CD needs whipper. An expired MakeMKV key or
// evaluation is not detected here.
func (d *daemon) checkTools(ctx context.Context) error {
	if d.cfg.MakeMKV.Key != "" {
		if err := bluray.WriteLicenseKey(d.cfg.MakeMKV.Key); err != nil {
			return fmt.Errorf("writing MakeMKV license key: %w", err)
		}
	}
	if err := subtitle.ValidateLanguages(d.cfg.Subtitle.OCRLanguages, nil); err != nil {
		return err
	}

	// Each probe gets its own deadline, so one slow tool cannot starve the
	// probes after it and wrongly disable a disc kind.
	probe := func(check func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(ctx, toolProbeTimeout)
		defer cancel()
		return check(ctx)
	}

	makemkvErr := probe(d.bluray.CheckTools)
	if errors.Is(makemkvErr, bluray.ErrNotInstalled) {
		makemkvErr = fmt.Errorf("%w (in the container image, set AMA_MAKEMKV_ACCEPT_EULA=yes after reading the MakeMKV EULA)", makemkvErr)
	}
	blurayErr := errors.Join(
		makemkvErr,
		probe(d.subtitleAnalyzer.CheckTools),
		d.subtitleConverter.CheckTools(),
		probe(d.subtitleMuxer.CheckTools),
	)
	cdErr := probe(d.cd.CheckTools)
	// Shutting down mid-probe fails every probe; that is not a missing tool.
	// run sees the same cancelled ctx and exits promptly.
	if ctx.Err() != nil {
		return nil
	}

	d.disabled = map[disc.DiscKind]error{}
	var banner []string
	for _, k := range []struct {
		kind disc.DiscKind
		err  error
	}{{disc.KindBluRay, blurayErr}, {disc.KindCD, cdErr}} {
		if k.err == nil {
			continue
		}
		// errors.Join separates with newlines; keep it to one log line.
		reason := errors.New(strings.ReplaceAll(k.err.Error(), "\n", "; "))
		d.disabled[k.kind] = reason
		msg := fmt.Sprintf("%s ripping disabled: %v", kindName(k.kind), reason)
		d.log.Warn(msg)
		banner = append(banner, msg)
	}
	d.web.SetToolWarnings(banner)
	return nil
}

// kindName is how a disc kind is named in user-facing messages.
func kindName(k disc.DiscKind) string {
	switch k {
	case disc.KindBluRay:
		return "Blu-ray"
	case disc.KindCD:
		return "CD"
	default:
		return k.String()
	}
}

// run starts the web server, the disc detector, and the rip pipeline, and
// blocks until ctx is cancelled (SIGINT/SIGTERM), then waits for graceful
// shutdown of both goroutines before returning. A failure in either the web
// server or the pipeline loop itself is returned; a failure ripping one
// disc is not — see runPipeline and handleDisc, which keep the daemon alive
// through anything short of ctx cancellation.
//
// pipelineCtx is a child of ctx, cancelled either by ctx itself or the
// moment the web server exits for any reason (including a bind failure).
// Without that, a bind failure would leave the detector and pipeline
// running headless indefinitely — nothing surfaces the confirm/queue UI,
// but a disc could still be detected and ripped with no way to ever confirm
// its identification — until a human notices and sends SIGINT. run should
// wind down promptly instead, the same way it does for any other fatal
// startup condition.
func (d *daemon) run(ctx context.Context) error {
	pipelineCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	var webErr error

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		webErr = d.web.Start(ctx)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		d.detector.Run(pipelineCtx)
	}()

	select {
	case <-d.web.Ready():
	case <-ctx.Done():
	}
	d.log.Info("web server ready", "addr", d.web.Addr())

	d.runPipeline(pipelineCtx)

	wg.Wait()
	if webErr != nil {
		return fmt.Errorf("web server: %w", webErr)
	}
	return nil
}

// runPipeline consumes disc.Detector events one at a time — "no background
// queue, one disc at a time; the drive is the queue" (docs/CLAUDE.md) — until
// ctx is cancelled or the events channel closes (which only happens once
// Run itself has returned, i.e. after ctx is already done).
func (d *daemon) runPipeline(ctx context.Context) {
	events := d.detector.Events()
	for {
		// An insertion waitForConfirmation consumed and left for us.
		if ev := d.replay; ev != nil && ctx.Err() == nil {
			d.replay = nil
			d.handleEvent(ctx, *ev)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			d.handleEvent(ctx, ev)
		case r := <-d.retry:
			// Drive events already queued happened first: a removal must
			// clear driveRip before handleRetry checks it.
			for pending := true; pending; {
				select {
				case ev, ok := <-events:
					if !ok {
						return
					}
					d.handleEvent(ctx, ev)
				default:
					pending = false
				}
			}
			d.handleRetry(ctx, r)
		}
	}
}

func (d *daemon) handleEvent(ctx context.Context, ev disc.Event) {
	switch ev.Type {
	case disc.DiscInserted:
		d.log.Info("disc inserted", "device", ev.Device)
		d.handleDisc(ctx, ev.Device, nil)
	case disc.DiscRemoved:
		d.log.Info("disc removed", "device", ev.Device)
		d.setDriveRip("")
	case disc.DriveError:
		d.log.Warn("drive error", "device", ev.Device, "err", ev.Err)
	case disc.DriveStalled:
		d.log.Warn("drive stalled", "device", ev.Device)
	default:
		d.log.Warn("unrecognized drive event", "type", ev.Type, "device", ev.Device)
	}
}

// handleDisc drives one disc through identification, ripping, and (for a
// Blu-ray) subtitle processing and *arr integration. Every error from here
// down is recorded on the manifest and logged, never returned or panicked:
// a failed disc must not kill the daemon (issue #13's AC).
//
// retry is nil for an insertion; for a retry (#91) it is the errored rip
// being re-run, whose manifest the rip reuses — see ripBluRay and ripCD.
func (d *daemon) handleDisc(ctx context.Context, device string, retry *retryOf) {
	d.disc.Lock()
	defer d.disc.Unlock()
	var ripID string
	defer func() { d.setDriveRip(ripID) }()
	mounted, err := disc.Detect(device, nil)
	if err != nil {
		d.log.Error("examining disc", "device", device, "err", err)
		return
	}
	mounted.Release = sync.OnceValue(mounted.Release) // ripDisc releases it early
	defer func() {
		if rerr := mounted.Release(); rerr != nil {
			d.log.Warn("releasing disc mount", "device", device, "err", rerr)
		}
	}()

	if reason := d.disabled[mounted.Kind]; reason != nil {
		d.rejectDisabled(ctx, device, mounted.Kind, reason)
		return
	}

	switch mounted.Kind {
	case disc.KindBluRay, disc.KindCD:
		ripID = d.ripDisc(ctx, device, mounted, retry)
	case disc.KindDVD:
		d.log.Warn("DVD ripping is out of scope for v1, skipping", "device", device)
		d.ejectIfConfigured(ctx, device)
	default:
		d.log.Warn("disc is not a Blu-ray, DVD, or CD; skipping", "device", device)
		d.ejectIfConfigured(ctx, device)
	}
}

// ripDisc runs a Blu-ray or CD rip as the active (cancelable) rip and returns
// its ID, as ripBluRay and ripCD do. Once the rip has finished — complete,
// errored, or canceled from the web UI — it ejects the disc if
// disc.eject_on_complete is set (#113). It does not eject when the ripper
// returned no ID — the disc left the drive (another may now be in it), the
// disc in the drive is not the retried rip's, or no manifest could be
// written — or when ctx was cancelled by shutdown, which leaves the rip
// unfinished. Ejecting an errored rip's disc means it cannot be retried
// (RetryBlocked) without reinserting it, so a rip stopped by an existing rip
// of the disc (keepDisc) is not ejected: it is waiting on a Replace (#77).
// mounted.Release must be safe to call again, as handleDisc makes it.
func (d *daemon) ripDisc(ctx context.Context, device string, mounted disc.MountedDisc, retry *retryOf) (ripID string) {
	d.keepDisc = false
	ripCtx, cancel := context.WithCancelCause(ctx)
	d.setActive(&activeRip{cancel: cancel})
	if mounted.Kind == disc.KindBluRay {
		ripID = d.ripBluRay(ripCtx, device, mounted, retry)
	} else {
		ripID = d.ripCD(ripCtx, device, retry)
	}
	d.setActive(nil)
	cancel(nil)
	if ripID != "" && ctx.Err() == nil && !d.keepDisc {
		// The drive refuses to eject (EBUSY) while the disc is mounted.
		if err := mounted.Release(); err != nil {
			d.log.Warn("releasing disc mount", "device", device, "err", err)
		}
		d.ejectIfConfigured(ctx, device)
	}
	return ripID
}

// rejectDisabled records a manifest error naming the missing tooling for a
// disc whose kind checkTools disabled, then ejects it, instead of letting the
// rip fail with a generic tool error partway through.
func (d *daemon) rejectDisabled(ctx context.Context, device string, kind disc.DiscKind, reason error) {
	discType, root := manifest.DiscTypeBluRay, d.cfg.Output.Movies
	if kind == disc.KindCD {
		discType, root = manifest.DiscTypeCD, d.cfg.Output.Music
	}
	m := manifest.New(discType, device)
	path := manifest.Path(root, m)
	if err := manifest.Write(path, m); err != nil {
		d.log.Error("writing initial manifest", "device", device, "err", err)
	} else {
		recordError(path, d.log, kindName(kind)+" ripping disabled at startup", reason)
	}
	d.ejectIfConfigured(ctx, device)
}

// msgRetryBusy is why a rip cannot be retried while a disc, or another
// retry, is being processed.
const msgRetryBusy = "A disc is being processed; wait for it to finish."

// errNothingToReplace is why a rip cannot be replaced: no existing rip is in
// its way (see Replaces).
var errNothingToReplace = errors.New("no existing rip is in this rip's way; retry it instead")

// retryOf is an errored rip to re-run (#91): its manifest and where it lives.
// replace re-runs it over the existing rip that stopped it (#77); see
// replaceRip.
type retryOf struct {
	m       *manifest.Manifest
	path    string
	replace bool
}

func (d *daemon) setDriveRip(id string) {
	d.driveMu.Lock()
	defer d.driveMu.Unlock()
	d.driveRip = id
}

func (d *daemon) inDrive(id string) bool {
	d.driveMu.Lock()
	defer d.driveMu.Unlock()
	return d.driveRip == id
}

// RetryBlocked implements web.Retrier: it returns why the rip m cannot be
// retried now, or "" if it can. Only an errored rip whose disc has stayed in
// the drive since can be, and only while no disc is being processed.
func (d *daemon) RetryBlocked(m *manifest.Manifest) string {
	if m.Status != manifest.StatusError {
		return "Only a failed rip can be retried."
	}
	if m.ID == "" || !d.inDrive(m.ID) {
		return "This rip's disc is no longer in the drive; reinsert it to rip it again."
	}
	if len(d.retry) > 0 || !d.disc.TryLock() {
		return msgRetryBusy
	}
	d.disc.Unlock()
	return ""
}

// Retry implements web.Retrier: it queues the errored rip m, whose manifest
// is at path, for the pipeline loop to re-run.
func (d *daemon) Retry(m *manifest.Manifest, path string) error {
	return d.queueRetry(retryOf{m: m, path: path})
}

// Replaces implements web.Retrier: it reports whether the errored rip m
// stopped because a rip that did not fail already holds its confirmed
// title's location, so retrying it needs Replace (#77).
func (d *daemon) Replaces(m *manifest.Manifest) bool {
	if m.Status != manifest.StatusError || !m.Identification.Confirmed {
		return false
	}
	existing, err := manifest.Read(manifest.Path(d.root(m), m))
	return err == nil && existing.ID != m.ID &&
		existing.Status != manifest.StatusError && existing.Status != manifest.StatusCanceled
}

// Replace implements web.Retrier: it queues the errored rip m, whose
// manifest is at path, to be re-run over the existing rip Replaces found.
func (d *daemon) Replace(m *manifest.Manifest, path string) error {
	if !d.Replaces(m) {
		return errNothingToReplace
	}
	return d.queueRetry(retryOf{m: m, path: path, replace: true})
}

func (d *daemon) queueRetry(r retryOf) error {
	if reason := d.RetryBlocked(r.m); reason != "" {
		return errors.New(reason)
	}
	select {
	case d.retry <- r:
		return nil
	default:
		return errors.New("another retry was queued first")
	}
}

// handleRetry re-runs a queued retry through handleDisc, the same path an
// insertion takes, after re-checking on the pipeline goroutine that the
// disc is still in the drive and the manifest is still that errored rip.
func (d *daemon) handleRetry(ctx context.Context, r retryOf) {
	if !d.inDrive(r.m.ID) {
		d.log.Warn("retry dropped: the rip's disc is no longer in the drive", "id", r.m.ID)
		return
	}
	m, err := manifest.Read(r.path)
	if err != nil {
		d.log.Error("retry dropped: reading manifest", "path", r.path, "err", err)
		return
	}
	if m.ID != r.m.ID || m.Status != manifest.StatusError {
		d.log.Warn("retry dropped: the manifest changed meanwhile", "path", r.path, "id", m.ID, "status", m.Status)
		return
	}
	d.log.Info("retrying rip", "id", m.ID, "device", m.Disc.Device)
	d.handleDisc(ctx, m.Disc.Device, &retryOf{m: m, path: r.path, replace: r.replace})
}

// root is the output root m's rip belongs under.
func (d *daemon) root(m *manifest.Manifest) string {
	if m.Disc.Type == manifest.DiscTypeCD {
		return d.cfg.Output.Music
	}
	return d.cfg.Output.Movies
}

func (d *daemon) ejectIfConfigured(ctx context.Context, device string) {
	if !d.cfg.Disc.EjectOnComplete {
		return
	}
	if err := d.eject(ctx); err != nil {
		d.log.Warn("eject failed", "device", device, "err", err)
	}
}

// waitForConfirmation polls the manifest at path until its identification is
// confirmed (by the web UI's POST /confirm/:id, or by an earlier caller
// auto-confirming it directly) or ctx is cancelled. There is no daemon-side
// event source for a web request — the web layer and the pipeline share
// nothing but the manifest file on disk (see internal/web/handlers.go's own
// doc comment) — so polling the file it already reads and writes is the
// simplest thing that is actually correct.
//
// It also consumes the detector's events, which runPipeline cannot read
// while handleDisc blocks here: a DiscRemoved returns errDiscRemoved, so a
// disc pulled while pending frees the pipeline instead of wedging it until
// a restart. A DiscInserted (the detector can lose a disc without
// reporting its removal) returns errDiscLost and is left in d.replay for
// runPipeline. Drive errors and stalls are only logged, as runPipeline would.
func (d *daemon) waitForConfirmation(ctx context.Context, path string) (*manifest.Manifest, error) {
	const pollInterval = 2 * time.Second
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var events <-chan disc.Event
	if d.detector != nil {
		events = d.detector.Events()
	}
	for {
		m, err := manifest.Read(path)
		if err != nil {
			return nil, fmt.Errorf("reading manifest %s: %w", path, err)
		}
		if m.Identification.Confirmed {
			return m, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		case ev, ok := <-events:
			if !ok {
				events = nil // detector stopped; ctx is done or about to be
				continue
			}
			switch ev.Type {
			case disc.DiscRemoved:
				d.log.Info("disc removed", "device", ev.Device)
				return nil, errDiscRemoved
			case disc.DiscInserted:
				// The detector lost the drive (stale polls) without
				// reporting a removal, so this may be a different disc.
				// Cancel this rip and leave the insertion for runPipeline;
				// never re-enter handleDisc from here.
				d.replay = &ev
				return nil, errDiscLost
			default:
				d.handleEvent(ctx, ev)
			}
		}
	}
}

// errDiscRemoved is waitForConfirmation's error for a disc removed while it
// waited.
var errDiscRemoved = errors.New("disc removed before confirmation")

// errDiscLost is waitForConfirmation's error for a DiscInserted with no
// removal before it: the drive lost track of the disc, which may or may not
// be the same one now.
var errDiscLost = errors.New("drive lost track of the disc before confirmation")

// markCanceled marks the manifest at path canceled with reason.
func (d *daemon) markCanceled(path, reason string) {
	d.log.Warn("rip canceled", "reason", reason, "path", path)
	if err := manifest.Cancel(path, reason); err != nil {
		d.log.Error("marking manifest canceled", "path", path, "err", err)
	}
}

// errRipCanceled is the cancel cause of a rip canceled from the web UI.
var errRipCanceled = errors.New("canceled from the web UI")

// activeRip is the rip handleDisc is running. Its context is cancelled with
// errRipCanceled by cancelActive, which kills makemkvcon/whipper.
type activeRip struct {
	id     string // manifest ID; "" until the ripper has written one
	cancel context.CancelCauseFunc
}

func (d *daemon) setActive(r *activeRip) {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	d.active = r
}

// setActiveID records the active rip's manifest ID, so cancelActive cancels
// only the rip the user asked to.
func (d *daemon) setActiveID(id string) {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	if d.active != nil {
		d.active.id = id
	}
}

// cancelActive cancels the active rip if its manifest ID is id, reporting
// whether it did. It is the web UI's Options.CancelRip. Rippers clear the
// ID once the disc is read, so a rip past that point is not canceled.
func (d *daemon) cancelActive(id string) bool {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	if d.active == nil || d.active.id == "" || d.active.id != id {
		return false
	}
	d.active.cancel(errRipCanceled)
	return true
}

// closeCancelWindow stops cancelActive accepting a cancel for the active rip
// and reports whether one already landed. Rippers call it once the tool has
// read the disc: past that point a cancel would only strand ripped media
// half-processed in the library. A cancel lands only under activeMu while
// the ID is set, so checking after clearing the ID cannot race one.
func (d *daemon) closeCancelWindow(ctx context.Context) bool {
	d.setActiveID("")
	return canceledByUser(ctx)
}

// canceledByUser reports whether ctx was cancelled by cancelActive.
func canceledByUser(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errRipCanceled)
}

// markIfCanceled marks the manifest at path canceled if ctx was cancelled by
// cancelActive. Rippers defer it once their manifest exists; any error the
// cancellation caused on the way out stays recorded alongside.
func (d *daemon) markIfCanceled(ctx context.Context, path string) {
	if canceledByUser(ctx) {
		d.markCanceled(path, errRipCanceled.Error())
	}
}

// relocate moves the manifest at oldPath to the canonical location
// manifest.Path/Dir now compute from m — which only resolves correctly once
// identification is confirmed and m.Identification.Title/Year (Blu-ray) or
// Artist/Album (CD) are set. Before confirmation, manifest.Dir falls back to
// m.ID for the directory name (see manifest.Dir's doc comment), so the
// manifest created at disc-insertion time necessarily starts somewhere
// manifest.Update's own path parameter does not follow automatically once
// those fields change. If the canonical path is unchanged (confirmation set
// no naming field, which should not normally happen) this is a no-op.
//
// If a manifest already exists at the canonical path — re-ripping a disc
// that was already archived is a legitimate scenario for a preservation
// tool — relocate refuses to touch it rather than silently overwriting a
// prior completed rip's manifest (and, since the caller then proceeds to
// rip into that same directory, its media files too). The exception is a
// prior rip whose status is error or canceled: that is a failed or abandoned
// attempt, not an archive,
// so a retry replaces its manifest and rips over it. Any other is
// errRipExists, which only a Replace (replaceRip, #77) clears. The caller is
// expected to abort the disc on any error from relocate; on every error
// path here the returned path is still oldPath's valid, already-written
// manifest, so the caller can record the error there.
func relocate(root string, m *manifest.Manifest, oldPath string) (newPath string, err error) {
	newPath = manifest.Path(root, m)
	if newPath == oldPath {
		return oldPath, nil
	}
	if _, statErr := os.Stat(newPath); statErr == nil {
		existing, rerr := manifest.Read(newPath)
		if rerr != nil {
			return oldPath, fmt.Errorf("reading existing manifest at %s: %w", newPath, rerr)
		}
		if existing.Status != manifest.StatusError && existing.Status != manifest.StatusCanceled {
			return oldPath, fmt.Errorf("manifest already exists at %s (status %s): %w", newPath, existing.Status, errRipExists)
		}
		// A failed or canceled rip is not worth preserving; let the retry
		// replace it.
	} else if !os.IsNotExist(statErr) {
		return oldPath, fmt.Errorf("checking for an existing manifest at %s: %w", newPath, statErr)
	}
	if err := manifest.Write(newPath, m); err != nil {
		return oldPath, fmt.Errorf("writing manifest at its confirmed location %s: %w", newPath, err)
	}
	// Move the rip's log beside the manifest. Renaming keeps any open handle
	// (startRipLog) writing to the same file, now at its new path.
	// Best-effort: losing the log must not abort the rip, and the caller
	// treats any error here as fatal.
	_ = os.Rename(manifest.LogPath(oldPath), manifest.LogPath(newPath))
	oldDir := parentDir(oldPath)
	if err := removeFileAndEmptyDir(oldPath, oldDir); err != nil {
		// The manifest already exists (and is authoritative) at newPath, so
		// this is a leftover cleanup failure, not a lost manifest. Log and
		// continue rather than aborting the rip over it.
		return newPath, fmt.Errorf("cleaning up pre-confirmation manifest at %s: %w", oldPath, err)
	}
	return newPath, nil
}

// relocateConfirmed is how the rippers relocate a confirmed rip: a Replace
// (retry.replace) first clears the existing rip with replaceRip, and an
// errRipExists keeps the disc in the drive (keepDisc) so it can be replaced.
func (d *daemon) relocateConfirmed(root string, m *manifest.Manifest, path string, retry *retryOf) (string, error) {
	// Never at the rip's own location: that is its own manifest, not one in
	// its way.
	if retry != nil && retry.replace && manifest.Path(root, m) != path {
		if err := replaceRip(root, m, time.Now(), d.cfg.Output.Movies, d.cfg.Output.Music); err != nil {
			d.keepDisc = true // still in the way; the Replace can be retried
			return path, fmt.Errorf("replacing the existing rip: %w", err)
		}
		d.log.Info("replaced existing rip", "dir", manifest.Dir(root, m))
	}
	newPath, err := relocate(root, m, path)
	if errors.Is(err, errRipExists) {
		d.keepDisc = true
	}
	return newPath, err
}

// errRipExists is relocate's error for a rip that did not fail already
// holding the confirmed location. A Replace from the web UI gets past it
// (#77).
var errRipExists = errors.New("refusing to overwrite an existing rip; replace it from the web UI")

// replaceRip clears the existing rip at m's confirmed location so relocate
// can put m there (#77): everything in its directory is deleted except its
// manifest and rip log, which are renamed to "{name}.replaced-{stamp}" for
// audit — names neither loadManifests nor whipper's *.log check match — and
// earlier replacements' such files. With no manifest there it does nothing.
// Like the web UI's Delete rip, after resolving symlinks it refuses a
// directory that is not strictly inside root, is or contains any of
// outputRoots, or holds another rip's manifest at any depth.
func replaceRip(root string, m *manifest.Manifest, now time.Time, outputRoots ...string) error {
	dir, err := filepath.EvalSymlinks(manifest.Dir(root, m))
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if dir == realRoot || !isWithin(realRoot, dir) {
		return fmt.Errorf("%s is not inside the output root %s", dir, root)
	}
	for _, r := range outputRoots {
		if rr, err := filepath.EvalSymlinks(r); r != "" && err == nil && isWithin(dir, rr) {
			return fmt.Errorf("%s is or contains the output root %s", dir, r)
		}
	}
	path := filepath.Join(dir, filepath.Base(manifest.Path(root, m)))
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err == nil && p != path && !e.IsDir() && strings.HasSuffix(e.Name(), ".manifest.json") {
			return fmt.Errorf("%s also holds another rip's manifest %s", dir, p)
		}
		return err
	})
	if err != nil {
		return err
	}
	logPath := manifest.LogPath(path)
	children, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	audit := func(name string) bool {
		return strings.HasPrefix(name, filepath.Base(path)+".replaced-") || strings.HasPrefix(name, filepath.Base(logPath)+".replaced-")
	}
	for _, c := range children {
		if p := filepath.Join(dir, c.Name()); p != path && p != logPath && !audit(c.Name()) {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
	}
	suffix := ".replaced-" + now.UTC().Format("20060102T150405Z")
	if err := os.Rename(logPath, logPath+suffix); err != nil && !os.IsNotExist(err) {
		return err
	}
	// Last, so a failure above leaves the old rip listed in the web UI.
	return os.Rename(path, path+suffix)
}

// isWithin reports whether p is base or lies beneath it, lexically.
func isWithin(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// startRipLog starts teeing the daemon's log into the rip log beside the
// manifest at manifestPath, returning the func that stops it. Failing to open
// the file only costs that rip its log, so it is a warning, not a rip error.
func (d *daemon) startRipLog(manifestPath string) (stop func()) {
	if d.ripLog == nil {
		return func() {}
	}
	stop, err := d.ripLog.start(manifest.LogPath(manifestPath))
	if err != nil {
		d.log.Warn("rip log unavailable", "err", err)
		return func() {}
	}
	return stop
}

func recordError(path string, log *slog.Logger, context string, err error) {
	log.Error(context, "err", err)
	if uerr := manifest.AddError(path, fmt.Sprintf("%s: %v", context, err)); uerr != nil {
		log.Error("recording error on manifest", "path", path, "err", uerr)
	}
}

func recordWarning(path string, log *slog.Logger, warning string) {
	log.Warn(warning, "path", path)
	if err := manifest.AddWarning(path, warning); err != nil {
		log.Error("recording warning on manifest", "path", path, "err", err)
	}
}
