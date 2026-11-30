package fairplay

import (
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkArm64DecryptParallel measures the same decryption across GOMAXPROCS
// cores. Each sample decrypts independently against the read-only template, with
// only the pooled scratch frames shared, so throughput scales with core count.
func BenchmarkArm64DecryptParallel(b *testing.B) {
	dir := os.Getenv("FAIRPLAY_ARM64_FIXTURE")
	if dir == "" {
		b.Skip("FAIRPLAY_ARM64_FIXTURE not set")
	}
	template, _ := os.ReadFile(filepath.Join(dir, "template.json"))
	sample, _ := os.ReadFile(filepath.Join(dir, "in.bin"))
	tmpl, err := ParseTemplate(template)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(sample)))
	b.RunParallel(func(pb *testing.PB) {
		buf := make([]byte, len(sample))
		for pb.Next() {
			copy(buf, sample)
			tmpl.DecryptSample(buf)
		}
	})
}
