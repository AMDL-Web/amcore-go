package motionvideo

import (
	"bytes"
	"errors"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testdata/clip.mp4 is FFmpeg's testsrc2 pattern laid out like Apple Music's
// animated covers: H.264 High with B-frames, BT.709 TV range, fragmented MP4,
// 36 frames of 160x160 at 30fps.
func clip(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/clip.mp4")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeAllFrames(t *testing.T, d Decoder) (int, []byte) {
	t.Helper()
	n := 0
	var first []byte
	for {
		f, err := d.Next()
		if err == io.EOF {
			return n, first
		}
		if err != nil {
			t.Fatalf("frame %d: %v", n, err)
		}
		if f.Image == nil {
			t.Fatalf("frame %d: nil image", n)
		}
		if f.Image.Rect.Dx() != 160 || f.Image.Rect.Dy() != 160 || f.Duration != time.Second/30 {
			t.Fatalf("frame %d: rect=%v dur=%v, want 160x160 @ %v", n, f.Image.Rect, f.Duration, time.Second/30)
		}
		if n == 0 {
			for y := range 160 {
				first = append(first, f.Image.Pix[y*f.Image.Stride:y*f.Image.Stride+160*4]...)
			}
		}
		n++
	}
}

func assertPlaysAndRewinds(t *testing.T, d Decoder) {
	t.Helper()
	n, first := decodeAllFrames(t, d)
	if n != 36 {
		t.Fatalf("decoded %d frames, want 36", n)
	}
	if _, err := d.Next(); err != io.EOF {
		t.Fatalf("Next after EOF = %v, want io.EOF", err)
	}
	if err := d.Rewind(); err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	again, first2 := decodeAllFrames(t, d)
	if again != 36 || !bytes.Equal(first, first2) {
		t.Fatalf("after rewind: %d frames, first identical=%v", again, bytes.Equal(first, first2))
	}

	f, err := os.Open("testdata/clip-first.png")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ref, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	var sum, count int
	for y := range 160 {
		for x := range 160 {
			r, g, b, _ := ref.At(x, y).RGBA()
			i := (y*160 + x) * 4
			for c, v := range []uint32{r >> 8, g >> 8, b >> 8} {
				diff := int(v) - int(first[i+c])
				sum += max(diff, -diff)
				count++
			}
		}
	}
	if mean := float64(sum) / float64(count); mean > 6 {
		t.Errorf("first frame mean RGB diff vs reference = %.2f (want <= 6)", mean)
	}
}

func TestWasmDecoderPlaysAndRewinds(t *testing.T) {
	if !Supported() {
		t.Skip("no wazero compiler for this architecture")
	}
	d, err := Open(clip(t))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	assertPlaysAndRewinds(t, d)
}

func TestPlayAndPlayFile(t *testing.T) {
	if !Supported() && !Hardware() {
		t.Skip("no supported decoder backend")
	}
	data := clip(t)
	d, err := Play(data)
	if err != nil {
		t.Fatal(err)
	}
	assertPlaysAndRewinds(t, d)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// Copy clip to temp file and verify PlayFile does not delete it on Close.
	p := filepath.Join(t.TempDir(), "cover.mp4")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	df, err := PlayFile(p)
	if err != nil {
		t.Fatal(err)
	}
	assertPlaysAndRewinds(t, df)
	if err := df.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("PlayFile deleted caller's file: %v", err)
	}
}

func TestSize(t *testing.T) {
	w, h, err := Size(clip(t))
	if err != nil {
		t.Fatal(err)
	}
	if w != 160 || h != 160 {
		t.Fatalf("Size = %dx%d, want 160x160", w, h)
	}
}

func TestWasmDecoderClosedAndIdempotent(t *testing.T) {
	if !Supported() {
		t.Skip("no wazero compiler for this architecture")
	}
	d, err := Open(clip(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := d.Next(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Next after Close = %v, want ErrClosed", err)
	}
	if err := d.Rewind(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Rewind after Close = %v, want ErrClosed", err)
	}
}

func TestDecoderRefusesInvalidInput(t *testing.T) {
	if _, err := Open([]byte("not an mp4")); err == nil {
		t.Error("Open accepted invalid bytes")
	}
	if _, err := Open(nil); err == nil {
		t.Error("Open accepted nil")
	}
	if _, _, err := Size([]byte("not an mp4")); err == nil {
		t.Error("Size accepted invalid bytes")
	}
}
