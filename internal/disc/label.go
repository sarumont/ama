//go:build linux

package disc

// UDF volume label reading (#90). Many Blu-rays carry no BDMV title XML, but
// every one carries a UDF logical volume identifier — the raw label
// (MARVELS_IRON_MAN_3_BLU_RAY) identify.Normalize was written for. A mount
// does not expose it, so it is read off the device itself, the way blkid
// does: the Anchor Volume Descriptor Pointer at sector 256 locates the Main
// Volume Descriptor Sequence, whose Logical Volume Descriptor holds the label.
// See ECMA-167 3/10 and OSTA UDF 2.50 2.2.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode/utf16"
)

const (
	udfSectorSize = 2048 // every optical medium
	udfAVDPSector = 256

	udfTagPVD  = 1
	udfTagAVDP = 2
	udfTagLVD  = 6
	udfTagTD   = 8 // terminating descriptor

	// A Main VDS is a handful of descriptors; the bound only stops a corrupt
	// extent length from reading the whole disc.
	udfMaxVDSSectors = 64
)

// readVolumeLabel returns device's UDF volume label, or "" if it cannot be
// read. The label only feeds identification, which carries on without it.
func readVolumeLabel(device string) string {
	// O_NONBLOCK as IoctlContentChecker does; the mount that preceded this
	// has already read these sectors, so the reads themselves are cheap.
	f, err := os.OpenFile(device, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	label, err := VolumeLabel(f)
	if err != nil {
		return ""
	}
	return label
}

// VolumeLabel reads the UDF volume label from a raw volume image: the
// Logical Volume Descriptor's identifier, falling back to the Primary Volume
// Descriptor's when that is empty. Trailing whitespace is trimmed.
func VolumeLabel(r io.ReaderAt) (string, error) {
	sector := make([]byte, udfSectorSize)
	if _, err := r.ReadAt(sector, udfAVDPSector*udfSectorSize); err != nil {
		return "", fmt.Errorf("read anchor volume descriptor: %w", err)
	}
	if tagID(sector, udfAVDPSector) != udfTagAVDP {
		return "", errors.New("no UDF anchor volume descriptor")
	}
	length := binary.LittleEndian.Uint32(sector[16:])
	location := int64(binary.LittleEndian.Uint32(sector[20:]))

	// Deliberately simpler than ECMA-167 3/8.4: the first descriptor of each
	// kind wins (no sequence numbers), Volume Descriptor Pointers are not
	// followed and the Reserve VDS is not tried. A pressed BD-ROM has one
	// LVD in one sequence, and a missed label only costs the TMDB query.
	var pvdLabel string
loop:
	for i := int64(0); i < min(int64(length/udfSectorSize), udfMaxVDSSectors); i++ {
		if _, err := r.ReadAt(sector, (location+i)*udfSectorSize); err != nil {
			return "", fmt.Errorf("read volume descriptor: %w", err)
		}
		switch tagID(sector, location+i) {
		case udfTagLVD:
			if label := decodeDString(sector[84 : 84+128]); label != "" {
				return label, nil
			}
		case udfTagPVD:
			if pvdLabel == "" {
				pvdLabel = decodeDString(sector[24 : 24+32])
			}
		case udfTagTD:
			break loop
		}
	}
	if pvdLabel == "" {
		return "", errors.New("no UDF volume identifier")
	}
	return pvdLabel, nil
}

// decodeDString decodes a UDF dstring (OSTA CS0): the last byte is the used
// length, the first a compression ID — 8 for one byte per character, 16 for
// UTF-16BE.
func decodeDString(field []byte) string {
	n := int(field[len(field)-1])
	if n < 2 || n > len(field)-1 {
		return ""
	}
	data := field[1:n]
	var s string
	switch field[0] {
	case 8:
		runes := make([]rune, len(data))
		for i, b := range data {
			runes[i] = rune(b) // Latin-1
		}
		s = string(runes)
	case 16:
		units := make([]uint16, len(data)/2)
		for i := range units {
			units[i] = binary.BigEndian.Uint16(data[2*i:])
		}
		s = string(utf16.Decode(units))
	default:
		return ""
	}
	return strings.TrimRight(s, " \x00")
}

// tagID returns a descriptor's tag identifier, or 0 when its recorded
// location is not the sector it was read from — not a UDF descriptor at all.
func tagID(sector []byte, at int64) uint16 {
	if int64(binary.LittleEndian.Uint32(sector[12:])) != at {
		return 0
	}
	return binary.LittleEndian.Uint16(sector)
}
