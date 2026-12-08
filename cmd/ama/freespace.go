package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/sarumont/ama/internal/bluray"
)

// cdSpaceBytes is the free space a CD rip needs in output.music: a full
// 80-minute CD is about 800 MB as raw PCM, so its FLAC output fits easily.
const cdSpaceBytes = 1_000_000_000

// ripHeadroomBytes is added to a Blu-ray rip's need: title info sizes are
// estimates, and subtitle OCR's scratch files land in output.temp too.
const ripHeadroomBytes = 1_000_000_000

// statFS reports the bytes free to an unprivileged user on the filesystem
// holding path's nearest existing ancestor: output.temp is only created once
// the first rip stages into it.
func statFS(path string) (uint64, error) {
	p := filepath.Clean(path)
	for {
		_, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) && filepath.Dir(p) != p {
			p = filepath.Dir(p)
			continue
		}
		if err != nil {
			return 0, err
		}
		var sfs syscall.Statfs_t
		if err := syscall.Statfs(p, &sfs); err != nil {
			return 0, fmt.Errorf("statfs %s: %w", p, err)
		}
		// f_frsize is the unit f_bavail counts in; f_bsize, the preferred
		// I/O size, can differ on network filesystems.
		unit := uint64(sfs.Frsize)
		if unit == 0 {
			unit = uint64(sfs.Bsize)
		}
		return sfs.Bavail * unit, nil
	}
}

// spaceNeed is how many bytes a rip will write under path.
type spaceNeed struct {
	path  string
	bytes uint64
}

// blurayNeeds estimates a Blu-ray rip's space needs from title info:
// makemkvcon writes every title at or above minTrackDuration (its
// --minlength) into temp, they are then moved into the library under root,
// and mkvmerge writes a *.processed.mkv about the feature's size beside them.
func blurayNeeds(tracks []bluray.Track, minTrackDuration int, featureBytes int64, temp, root string) []spaceNeed {
	ripped := uint64(ripHeadroomBytes)
	for _, t := range tracks {
		if t.DurationSeconds >= minTrackDuration && t.SizeBytes > 0 {
			ripped += uint64(t.SizeBytes)
		}
	}
	return []spaceNeed{{temp, ripped}, {root, uint64(max(featureBytes, 0))}}
}

// checkFreeSpace reports whether each path has room for its need plus every
// need before it, recording a manifest error ("need ~X GB on <path>, Y GB
// free") on the first that does not. needs are in the order data flows:
// staged titles move into the library, so it needs room for them too —
// whether by copy from another filesystem or, on the same one, because they
// are still there beside the processed copy. A path whose free space cannot
// be read is a warning and goes unchecked, not a reason to refuse the rip.
func (d *daemon) checkFreeSpace(manifestPath string, needs ...spaceNeed) bool {
	stat := d.statFS
	if stat == nil {
		stat = statFS
	}
	var total uint64
	for _, n := range needs {
		total += n.bytes
		free, err := stat(n.path)
		if err != nil {
			recordWarning(manifestPath, d.log, fmt.Sprintf("checking free space: %v", err))
			continue
		}
		if total > free {
			recordError(manifestPath, d.log, "checking free space", fmt.Errorf(
				"need ~%s on %s, %s free", formatGB(total), n.path, formatGB(free)))
			return false
		}
	}
	return true
}

func formatGB(b uint64) string {
	return fmt.Sprintf("%.1f GB", float64(b)/1e9)
}
