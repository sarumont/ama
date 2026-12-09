//go:build linux

package disc

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"
)

// udfImage builds a minimal UDF volume: an AVDP at sector 256 pointing at a
// Main VDS at sector 32 holding a PVD, an LVD and a terminating descriptor.
func udfImage(pvd, lvd []byte) []byte {
	img := make([]byte, (udfAVDPSector+1)*udfSectorSize)
	tag := func(sector int, id uint16) []byte {
		s := img[sector*udfSectorSize : (sector+1)*udfSectorSize]
		binary.LittleEndian.PutUint16(s, id)
		binary.LittleEndian.PutUint32(s[12:], uint32(sector))
		return s
	}
	avdp := tag(udfAVDPSector, udfTagAVDP)
	binary.LittleEndian.PutUint32(avdp[16:], 16*udfSectorSize)
	binary.LittleEndian.PutUint32(avdp[20:], 32)
	copy(tag(32, udfTagPVD)[24:24+32], pvd)
	copy(tag(33, udfTagLVD)[84:84+128], lvd)
	tag(34, udfTagTD)
	// Past the terminator: must not be read as the label.
	copy(tag(35, udfTagLVD)[84:84+128], dstring8(128, "WRONG"))
	return img
}

// dstring8 encodes s as an 8-bit (compression ID 8) dstring of size n.
func dstring8(n int, s string) []byte {
	b := make([]byte, n)
	b[0] = 8
	copy(b[1:], s)
	b[n-1] = byte(1 + len(s))
	return b
}

// dstring16 encodes s as a UTF-16BE (compression ID 16) dstring of size n.
func dstring16(n int, s string) []byte {
	b := make([]byte, n)
	b[0] = 16
	units := utf16.Encode([]rune(s))
	for i, u := range units {
		binary.BigEndian.PutUint16(b[1+2*i:], u)
	}
	b[n-1] = byte(1 + 2*len(units))
	return b
}

func TestVolumeLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		img     []byte
		want    string
		wantErr bool
	}{
		{
			name: "8-bit logical volume identifier",
			img:  udfImage(dstring8(32, "PVD"), dstring8(128, "MARVELS_IRON_MAN_3_BLU_RAY")),
			want: "MARVELS_IRON_MAN_3_BLU_RAY",
		},
		{
			name: "UTF-16 logical volume identifier",
			img:  udfImage(nil, dstring16(128, "AMÉLIE")),
			want: "AMÉLIE",
		},
		{
			name: "trailing padding trimmed",
			img:  udfImage(nil, dstring8(128, "IRON_MAN_3   ")),
			want: "IRON_MAN_3",
		},
		{
			name: "empty LVD falls back to the PVD",
			img:  udfImage(dstring8(32, "IRON_MAN_3"), nil),
			want: "IRON_MAN_3",
		},
		{
			name:    "no identifier at all",
			img:     udfImage(nil, nil),
			wantErr: true,
		},
		{
			name: "length byte past the field is ignored",
			img: udfImage(dstring8(32, "IRON_MAN_3"), func() []byte {
				b := dstring8(128, "JUNK")
				b[127] = 200
				return b
			}()),
			want: "IRON_MAN_3",
		},
		{
			name: "descriptor at the wrong location is ignored",
			img: func() []byte {
				img := udfImage(dstring8(32, "IRON_MAN_3"), dstring8(128, "MISPLACED"))
				binary.LittleEndian.PutUint32(img[33*udfSectorSize+12:], 99)
				return img
			}(),
			want: "IRON_MAN_3",
		},
		{
			name:    "not UDF",
			img:     make([]byte, (udfAVDPSector+1)*udfSectorSize),
			wantErr: true,
		},
		{
			name:    "too short to hold an anchor",
			img:     make([]byte, udfSectorSize),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := VolumeLabel(bytes.NewReader(tt.img))
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("label = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDetectReadsVolumeLabel(t *testing.T) {
	t.Parallel()

	device := filepath.Join(t.TempDir(), "sr0.img")
	if err := os.WriteFile(device, udfImage(nil, dstring8(128, "IRON_MAN_3")), 0o644); err != nil {
		t.Fatal(err)
	}
	mount := func(string) (string, bool, func() error, error) {
		return mountLayout(t, "BDMV/"), false, func() error { return nil }, nil
	}

	disc, err := detect(device, fakeContentChecker{content: ContentData1}, mount)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if disc.VolumeLabel != "IRON_MAN_3" {
		t.Errorf("VolumeLabel = %q, want %q", disc.VolumeLabel, "IRON_MAN_3")
	}
	if disc.Kind != KindBluRay {
		t.Errorf("kind = %v, want %v", disc.Kind, KindBluRay)
	}
}
