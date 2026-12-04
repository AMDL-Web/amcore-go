package fairplay

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestArm64TemplateDecrypts decrypts a captured arm64 stream the way the macOS
// backend's clients do: the template from /key, the sample from the stream, and
// the plaintext the same runtime produced as the oracle. The fixture is key
// material, so it is not in the repository; the test runs only when
// FAIRPLAY_ARM64_FIXTURE names a directory holding template.json, in.bin and
// out.bin.
func TestArm64TemplateDecrypts(t *testing.T) {
	dir := os.Getenv("FAIRPLAY_ARM64_FIXTURE")
	if dir == "" {
		t.Skip("FAIRPLAY_ARM64_FIXTURE not set")
	}
	template, err := os.ReadFile(filepath.Join(dir, "template.json"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := os.ReadFile(filepath.Join(dir, "out.bin"))
	if err != nil {
		t.Fatal(err)
	}
	sample, err := os.ReadFile(filepath.Join(dir, "in.bin"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := ParseTemplate(template)
	if err != nil {
		t.Fatalf("ParseTemplate: %v", err)
	}
	if tmpl.aes == nil && tmpl.arm64 == nil {
		t.Fatal("template did not parse as arm64 or verified AES-128-CBC")
	}
	got := append([]byte(nil), sample...)
	tmpl.DecryptSample(got)
	for i := range got {
		if i >= len(plain) || got[i] != plain[i] {
			t.Fatalf("byte %d: got %02x want %02x", i, got[i], plain[i])
		}
	}
}

func BenchmarkArm64Decrypt(b *testing.B) {
	dir := os.Getenv("FAIRPLAY_ARM64_FIXTURE")
	if dir == "" {
		b.Skip("FAIRPLAY_ARM64_FIXTURE not set")
	}
	template, _ := os.ReadFile(filepath.Join(dir, "template.json"))
	sample, err := os.ReadFile(filepath.Join(dir, "in.bin"))
	if err != nil {
		b.Fatal(err)
	}
	tmpl, err := ParseTemplate(template)
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, len(sample))
	b.SetBytes(int64(len(sample)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		copy(buf, sample)
		tmpl.DecryptSample(buf)
	}
}

// TestArm64FramePoolRestores8ByteSlots ensures reusing a pooled scratchFrame
// restores all 8 bytes of every written frame slot (including st8 slots) and
// produces identical plaintext across concurrent and repeated calls.
func TestArm64FramePoolRestores8ByteSlots(t *testing.T) {
	raw, err := os.ReadFile("data/template.json")
	if err != nil {
		t.Skip("data/template.json not present")
	}
	a, err := parseArm64Template(raw)
	if err != nil {
		t.Fatalf("parseArm64Template: %v", err)
	}
	tmpl := &Template{arm64: a}

	// Poison the upper 4 bytes of every written slot in a pooled scratchFrame
	// owned by tmpl.arm64, then verify decryptSampleArm64 restores all 8 bytes.
	sample := make([]byte, 0x4af6)
	for i := range sample {
		sample[i] = byte(i*31 + 7)
	}
	want := append([]byte(nil), sample...)
	tmpl.DecryptSample(want)

	dirty := &scratchFrame{
		frame: append([]byte(nil), tmpl.arm64.frame...),
		owner: tmpl.arm64,
	}
	for _, off := range arm64FrameWritten {
		for k := uint32(0); k < 8; k++ {
			dirty.frame[off+k] ^= 0xff
		}
	}
	framePool.Put(dirty)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 16; iter++ {
				got := append([]byte(nil), sample...)
				tmpl.DecryptSample(got)
				if !bytes.Equal(got, want) {
					t.Errorf("concurrent/reused decrypt diverged on iter %d", iter)
					return
				}
			}
		}()
	}
	wg.Wait()
}
