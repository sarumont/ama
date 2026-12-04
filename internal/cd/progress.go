package cd

import (
	"bytes"
	"io"
	"regexp"
	"strconv"
	"sync"
)

// Progress is a CD rip's progress: which track whipper is on, out of how
// many, and the overall percentage (0–100) across the whole disc.
type Progress struct {
	Track, Tracks int
	Percent       float64
}

// whipper has no machine-readable progress output. Two of its
// human-readable lines carry what Progress needs (verified against the
// v0.10.0 source, the version ExpectedVersion pins):
//
//   - whipper/command/cd.py logs "ripping track N of M[ (try K)]: <file>"
//     as each track (or retry) starts.
//   - whipper/extern/task/task.py's SyncRunner prints
//     "<description> NN %" on stdout, '\r'-terminated, while a track's
//     cdparanoia ReadVerifyTrackTask runs. The description for its read and
//     verify passes is "Reading track N of M ..." and
//     "Verifying track N of M ...".
//
// Within a track, reading counts as the first half and verifying as the
// second; whipper's CRC, encode and tagging subtasks that follow are quick
// and carry no track number, so they are ignored.
var (
	trackStartRe = regexp.MustCompile(`ripping track (\d+) of (\d+)`)
	trackPassRe  = regexp.MustCompile(`(Reading|Verifying) track (\d+) of (\d+).*?(\d+) %\s*$`)
)

// progressParser turns whipper's stdout and stderr into Progress reports.
// Each stream gets its own writer (so a partial line on one never joins a
// line on the other); exec copies the two concurrently, so the shared
// callback is serialized under mu.
type progressParser struct {
	mu         sync.Mutex
	onProgress func(Progress)
}

// writer returns an io.Writer for one output stream.
func (p *progressParser) writer() io.Writer {
	return &crlfSplitter{onLine: p.line}
}

func (p *progressParser) line(line []byte) {
	var track, tracks int
	var within float64
	if m := trackPassRe.FindSubmatch(line); m != nil {
		track, tracks = atoi(m[2]), atoi(m[3])
		pct := min(float64(atoi(m[4])), 100)
		within = pct / 200
		if string(m[1]) == "Verifying" {
			within += 0.5
		}
	} else if m := trackStartRe.FindSubmatch(line); m != nil {
		track, tracks = atoi(m[1]), atoi(m[2])
	} else {
		return
	}
	if track < 1 || tracks < track {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onProgress(Progress{
		Track:   track,
		Tracks:  tracks,
		Percent: 100 * (float64(track-1) + within) / float64(tracks),
	})
}

func atoi(b []byte) int {
	n, _ := strconv.Atoi(string(b))
	return n
}

// crlfSplitter calls onLine for each '\r'- or '\n'-terminated line written
// to it, buffering a partial trailing line across writes. '\r' matters:
// whipper redraws its progress meter in place rather than printing new
// lines.
type crlfSplitter struct {
	onLine func([]byte)
	buf    []byte
}

func (w *crlfSplitter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexAny(w.buf, "\r\n")
		if i < 0 {
			break
		}
		if i > 0 {
			w.onLine(w.buf[:i])
		}
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}
