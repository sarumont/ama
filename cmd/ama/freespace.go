package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/sarumont/ama/internal/bluray"
)

// cdSpaceBytes is the free space a CD rip needs in output.music: a full
// 80-minute CD is about 800 MB as raw PCM, so its FLAC output fits easily.
const cdSpaceBytes = 1_000_000_000

// stagingHeadroomBytes is added to a Blu-ray rip's output.temp need: title
// info sizes are estimates, and subtitle OCR's scratch files land there too.
const stagingHeadroomBytes = 1_000_000_000

// fsSpace describes the filesystem holding a path: bytes free to an
// unprivileged user, and the device it lives on, so two paths on one
// filesystem have their needs added together.
type fsSpace struct {
	Free uint64
	Dev  uint64
}

// statFS reports fsSpace for path's nearest existing ancestor: output.temp
// is only created once the first rip stages into it.
func statFS(path string) (fsSpace, error) {
	p := filepath.Clean(path)
	for {
		fi, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) && filepath.Dir(p) != p {
			p = filepath.Dir(p)
			continue
		}
		if err != nil {
			return fsSpace{}, err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fsSpace{}, fmt.Errorf("stat %s: no device information", p)
		}
		var sfs syscall.Statfs_t
		if err := syscall.Statfs(p, &sfs); err != nil {
			return fsSpace{}, fmt.Errorf("statfs %s: %w", p, err)
		}
		// f_frsize is the unit f_bavail counts in; f_bsize, the preferred
		// I/O size, can differ on network filesystems.
		unit := uint64(sfs.Frsize)
		if unit == 0 {
			unit = uint64(sfs.Bsize)
		}
		return fsSpace{Free: sfs.Bavail * unit, Dev: uint64(st.Dev)}, nil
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
	ripped := uint64(stagingHeadroomBytes)
	for _, t := range tracks {
		if t.DurationSeconds >= minTrackDuration && t.SizeBytes > 0 {
			ripped += uint64(t.SizeBytes)
		}
	}
	return []spaceNeed{
		{temp, ripped},
		// On the same filesystem as temp this move is a rename, so only the
		// processed copy is added to the total.
		{root, uint64(max(featureBytes, 0))},
	}
}

// checkFreeSpace reports whether every filesystem has room for the needs on
// it, recording a manifest error ("need ~X GB on <path>, Y GB free") on the
// first one that does not. needs are in the order data flows: each path also
// receives everything written to the paths before it (staged titles move
// into the library), unless it shares their filesystem, where that move is a
// rename and costs nothing more. A path whose free space cannot be read is a
// warning and goes unchecked, not a reason to refuse the rip.
func (d *daemon) checkFreeSpace(manifestPath string, needs ...spaceNeed) bool {
	stat := d.statFS
	if stat == nil {
		stat = statFS
	}
	type fsNeed struct {
		paths []string
		bytes uint64
		free  uint64
	}
	var devs []uint64
	byDev := make(map[uint64]*fsNeed)
	var total uint64
	for _, n := range needs {
		total += n.bytes
		s, err := stat(n.path)
		if err != nil {
			recordWarning(manifestPath, d.log, fmt.Sprintf("checking free space: %v", err))
			continue
		}
		f, ok := byDev[s.Dev]
		if !ok {
			f = &fsNeed{free: s.Free, bytes: total - n.bytes}
			byDev[s.Dev] = f
			devs = append(devs, s.Dev)
		}
		f.bytes += n.bytes
		if !slices.Contains(f.paths, n.path) {
			f.paths = append(f.paths, n.path)
		}
	}
	for _, dev := range devs {
		f := byDev[dev]
		if f.bytes > f.free {
			recordError(manifestPath, d.log, "checking free space", fmt.Errorf(
				"need ~%s on %s, %s free", formatGB(f.bytes), strings.Join(f.paths, " and "), formatGB(f.free)))
			return false
		}
	}
	return true
}

func formatGB(b uint64) string {
	return fmt.Sprintf("%.1f GB", float64(b)/1e9)
}
