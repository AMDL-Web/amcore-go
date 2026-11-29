package player

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The cache gives back what it kept, at the quality asked for or a better
// one, and drops what was played longest ago once over its limit.
func TestCache(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir, 400)
	store := func(id string, st *StreamInfo, n int) {
		f := c.part(st)
		f.Write(make([]byte, n))
		f.Close()
		c.keep(id, st.Quality, st, f.Name(), int64(n))
	}
	store("1", &StreamInfo{Quality: "lossless", Type: "m4a", Gain: -3}, 100)
	dl, st, ok := c.Lookup("1", "high")
	if !ok || dl.size != 100 || st.Type != "m4a" || st.Gain != -3 {
		t.Fatalf("lookup: %v %+v", ok, st)
	}
	dl.Close()
	old := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(dir, cacheKey("1", "lossless")+".m4a"), old, old)
	store("2", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	store("3", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	store("4", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	store("5", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	if _, _, ok := c.Lookup("1", "high"); ok {
		t.Error("kept the song played longest ago")
	}
	if _, _, ok := c.Lookup("2", "lossless"); ok {
		t.Error("found a high quality song for lossless")
	}
	if dl, _, ok := c.Lookup("5", "high"); !ok {
		t.Error("dropped the song just kept")
	} else {
		dl.Close()
	}
	if n := c.Size(); n > 400 {
		t.Errorf("takes %d of 400", n)
	}
	c.Clear()
	if n := c.Size(); n != 0 {
		t.Errorf("cleared to %d", n)
	}
}

// A song kept at Hi-Res Lossless plays for a request at Lossless or below,
// and one kept at Lossless does not for a request at Hi-Res Lossless: it
// would play without the rates past 48 kHz that were asked for.
func TestCacheServesTheLevelsBelow(t *testing.T) {
	c := NewCache(t.TempDir(), 1000)
	keep := func(id, quality string) {
		st := &StreamInfo{Quality: quality, Type: "m4a"}
		f := c.part(st)
		f.Write(make([]byte, 100))
		f.Close()
		c.keep(id, quality, st, f.Name(), 100)
	}
	keep("hi", "hires")
	keep("lo", "lossless")
	for _, want := range []struct {
		id, quality string
		found       bool
	}{
		{"hi", "high", true}, {"hi", "lossless", true}, {"hi", "hires", true},
		{"lo", "high", true}, {"lo", "lossless", true}, {"lo", "hires", false},
	} {
		if got := c.Has(want.id, want.quality); got != want.found {
			t.Errorf("song kept as %s, asked for at %s: found %v", map[string]string{"hi": "hires", "lo": "lossless"}[want.id], want.quality, got)
		}
	}
}

// With Dolby Atmos on, a song's Dolby Atmos version is kept apart, by how
// it plays: the binaural one for headphones never serves speakers, nor the
// downmix headphones, and neither serves a level. A song kept at a level
// serves Dolby Atmos only where it says the song has no such version, as
// one kept with Dolby Atmos off may have one.
func TestCacheKeepsDolbyAtmosApart(t *testing.T) {
	c := NewCache(t.TempDir(), 10000)
	keep := func(id, ask string, st StreamInfo) {
		st.Type = "m4a"
		f := c.part(&st)
		f.Write(make([]byte, 100))
		f.Close()
		c.keep(id, ask, &st, f.Name(), 100)
	}
	headphones, speakers := Ask("hires", AtmosHeadphones), Ask("hires", AtmosSpeakers)
	keep("atmos", headphones, StreamInfo{Quality: "atmos-binaural"})
	keep("plain", headphones, StreamInfo{Quality: "hires", NoAtmos: true})
	keep("before", "hires", StreamInfo{Quality: "hires"})
	keep("efficient", "efficient", StreamInfo{Quality: "efficient"})
	for _, want := range []struct {
		id, ask string
		found   string
	}{
		{"atmos", headphones, "atmos-binaural"},
		{"atmos", speakers, ""},
		{"atmos", "hires", ""},
		{"atmos", "high", ""},
		{"plain", headphones, "hires"},
		{"plain", speakers, "hires"},
		{"plain", "lossless", "hires"},
		{"before", "hires", "hires"},
		{"before", headphones, ""},
		{"efficient", "efficient", "efficient"},
		{"efficient", "high", ""},
	} {
		f, st, ok := c.find(want.id, want.ask)
		got := ""
		if ok {
			got = st.Quality
			f.Close()
		}
		if got != want.found {
			t.Errorf("%s asked as %s: found %q, want %q", want.id, want.ask, got, want.found)
		}
	}
}
