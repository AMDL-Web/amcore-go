//go:build darwin

package motionvideo

import (
	"bytes"
	"errors"
	"image"
	"os"
	"path/filepath"
	"testing"
	"unsafe"
)

func TestHardwarePlaysAndRewinds(t *testing.T) {
	if !Hardware() {
		t.Skip("AVFoundation unavailable")
	}
	d, err := openHardware(clip(t))
	if err != nil {
		t.Fatal(err)
	}
	assertPlaysAndRewinds(t, d)
	path := d.(*hardware).path
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("temporary file was not removed on Close: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Errorf("second Close failed: %v", err)
	}
	if _, err := d.Next(); !errors.Is(err, ErrClosed) {
		t.Errorf("Next after Close = %v, want ErrClosed", err)
	}
	if err := d.Rewind(); !errors.Is(err, ErrClosed) {
		t.Errorf("Rewind after Close = %v, want ErrClosed", err)
	}
}

func TestHardwareFilePreservesSource(t *testing.T) {
	if !Hardware() {
		t.Skip("AVFoundation unavailable")
	}
	p := filepath.Join(t.TempDir(), "cached.mp4")
	if err := os.WriteFile(p, clip(t), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := openHardwareFile(p)
	if err != nil {
		t.Fatal(err)
	}
	assertPlaysAndRewinds(t, d)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("openHardwareFile removed caller's file on Close: %v", err)
	}
}

func bgraFrame() (pix []byte, row int) {
	row = 456*4 + 64
	pix = make([]byte, row*456)
	for i := range pix {
		pix[i] = byte(i*7 + i/row*13)
	}
	return pix, row
}

func TestToRGBAAccelerated(t *testing.T) {
	m := media()
	if m == nil {
		t.Skip("no AVFoundation")
	}
	if m.permute == nil {
		t.Fatal("Accelerate did not load; falling back to pure-Go swizzle")
	}
	pix, row := bgraFrame()
	fast := image.NewRGBA(image.Rect(0, 0, 456, 456))
	slow := image.NewRGBA(image.Rect(0, 0, 456, 456))
	toRGBA(m.permute, fast, unsafe.Pointer(&pix[0]), row)
	toRGBA(nil, slow, unsafe.Pointer(&pix[0]), row)
	if !bytes.Equal(fast.Pix, slow.Pix) {
		t.Fatal("Accelerate BGRA->RGBA output differs from Go fallback")
	}
	if slow.Pix[0] != pix[2] || slow.Pix[2] != pix[0] || slow.Pix[3] != pix[3] {
		t.Fatal("red and blue channels were not swapped")
	}
	// Verify empty image does not panic.
	toRGBA(m.permute, image.NewRGBA(image.Rect(0, 0, 0, 0)), unsafe.Pointer(&pix[0]), row)
}

func BenchmarkToRGBA(b *testing.B) {
	m := media()
	if m == nil {
		b.Skip("no AVFoundation")
	}
	pix, row := bgraFrame()
	img := image.NewRGBA(image.Rect(0, 0, 456, 456))
	for _, c := range []struct {
		name    string
		permute func(src, dst *vImageBuffer, order *[4]uint8, flags uint32) int
	}{{"accelerate", m.permute}, {"go", nil}} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				toRGBA(c.permute, img, unsafe.Pointer(&pix[0]), row)
			}
		})
	}
}
