package fairplay

import (
	"os"
	"path/filepath"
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
	if !tmpl.FastPath() {
		t.Fatal("template did not activate verified AES-128-CBC fast path")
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
