package download

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func box(typ string, payload []byte) []byte {
	b := make([]byte, 8, 8+len(payload))
	binary.BigEndian.PutUint32(b, uint32(8+len(payload)))
	copy(b[4:], typ)
	return append(b, payload...)
}

func encodeJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodePNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func webp(declared uint32, body int) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WEBP")
	binary.LittleEndian.PutUint32(b[4:8], declared)
	return append(b, make([]byte, body)...)
}

func TestCheckComplete(t *testing.T) {
	jpg := encodeJPEG(t)
	pngData := encodePNG(t)
	mp4 := append(append(box("ftyp", []byte("isom\x00\x00\x02\x00")), box("moov", make([]byte, 40))...), box("mdat", make([]byte, 100))...)
	heic := append(box("ftyp", []byte("heic\x00\x00\x00\x00")), box("meta", make([]byte, 20))...)

	tests := []struct {
		name       string
		data       []byte
		incomplete bool
	}{
		{"jpeg whole", jpg, false},
		{"jpeg truncated", jpg[:len(jpg)/2], true},
		{"png whole", pngData, false},
		{"png truncated", pngData[:len(pngData)-20], true},
		{"webp whole", webp(4+20, 20), false},
		{"webp truncated", webp(4+200, 20), true},
		{"mp4 whole", mp4, false},
		{"mp4 truncated mdat", mp4[:len(mp4)-30], true},
		{"mp4 without moov", append(box("ftyp", []byte("isom\x00\x00\x02\x00")), box("mdat", make([]byte, 10))...), true},
		{"heic without moov", heic, false},
		{"empty", nil, true},
		{"unknown format", []byte("plain text, not media"), false},
	}
	dir := t.TempDir()
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(dir, string(rune('a'+i)))
			if err := os.WriteFile(p, tt.data, 0644); err != nil {
				t.Fatal(err)
			}
			err := CheckComplete(p)
			if got := errors.Is(err, ErrIncomplete); got != tt.incomplete {
				t.Errorf("incomplete = %v (err %v), want %v", got, err, tt.incomplete)
			}
		})
	}
}
