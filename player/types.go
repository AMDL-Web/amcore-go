package player

import (
	"math"
	"strings"

	ammp4 "github.com/AMDL-Web/amcore-go/mp4"
)

// StreamInfo describes a playable audio stream. It is the metadata the cache
// keeps beside a downloaded song and the loudness information the engine uses
// for Sound Check; the network URL itself is never written to the cache.
type StreamInfo struct {
	URL        string  `json:"url"`
	Type       string  `json:"type"` // m4a: ALAC or AAC in an MP4
	Quality    string  `json:"quality,omitempty"`
	NoAtmos    bool    `json:"noAtmos,omitempty"`
	BitRate    int     `json:"bitRate,omitempty"`
	SampleRate int     `json:"sampleRate,omitempty"`
	BitDepth   int     `json:"bitDepth,omitempty"`
	Size       int64   `json:"size,omitempty"`
	Peak       float64 `json:"peak,omitempty"`
	Gain       float64 `json:"gain,omitempty"`
	AlbumPeak  float64 `json:"albumPeak,omitempty"`
	AlbumGain  float64 `json:"albumGain,omitempty"`
}

// Format reports the decoded audio stream format.
type Format struct {
	Codec      string `json:"codec"`
	SampleRate int    `json:"sampleRate"`
	BitDepth   int    `json:"bitDepth"`
}

// Qualities are Apple Music's audio levels, worst first.
var Qualities = []string{"efficient", "high", "lossless", "hires"}

// How a song that has a Dolby Atmos version plays, apart from the level.
const (
	AtmosOff        = ""
	AtmosHeadphones = "headphones"
	AtmosSpeakers   = "speakers"
)

// AtmosQualities are the stream qualities of the two stereo Dolby Atmos
// renderings, by the setting they were asked with.
var AtmosQualities = map[string]string{
	AtmosHeadphones: "atmos-binaural",
	AtmosSpeakers:   "atmos-downmix",
}

// IsAtmos reports whether quality is one of AtmosQualities.
func IsAtmos(quality string) bool {
	return quality == AtmosQualities[AtmosHeadphones] || quality == AtmosQualities[AtmosSpeakers]
}

// Ask joins a level and an Atmos setting into the quality key a source is
// asked for. SplitAsk takes one apart.
func Ask(level, atmos string) string {
	if atmos == AtmosOff {
		return level
	}
	return level + "+" + atmos
}

// SplitAsk is the level and the Dolby Atmos setting an Ask joined; an Atmos
// setting it doesn't know is off.
func SplitAsk(ask string) (level, atmos string) {
	level, atmos, _ = strings.Cut(ask, "+")
	if _, ok := AtmosQualities[atmos]; !ok {
		atmos = AtmosOff
	}
	return level, atmos
}

// LoudnessInfo turns MP4 loudness metadata into the gain fields of a stream.
func LoudnessInfo(l *ammp4.Loudness) *StreamInfo {
	if l == nil {
		return nil
	}
	st := &StreamInfo{
		Gain: l.SoundCheckGain(),
		Peak: l.Peak,
	}
	if l.Album != nil {
		st.AlbumGain = l.Album.SoundCheckGain()
		st.AlbumPeak = l.Album.Peak
	}
	return st
}

// NormalizeGain is the linear gain of gainDB, limited so that a lift doesn't
// clip at peak. A peak past full scale only prevents a lift; it never turns
// the sound down further than its gain.
func NormalizeGain(gainDB, peak float64) float64 {
	if gainDB == 0 && peak == 0 {
		return 1
	}
	g := math.Pow(10, gainDB/20)
	if peak > 0 {
		g = min(g, max(1, 1/peak))
	}
	return g
}

// SoundCheckGain is the linear gain that loudness metadata gives a track when
// Sound Check is enabled, target loudness -16 LKFS with true-peak limiting.
func SoundCheckGain(l *ammp4.Loudness, enabled bool) float64 {
	if !enabled || l == nil {
		return 1
	}
	return NormalizeGain(l.SoundCheckGain(), l.Peak)
}

// StreamGain is the normalizing gain of st, at the album's loudness when
// album is true, or 1 where the source didn't measure it.
func StreamGain(st *StreamInfo, album bool) float64 {
	if st == nil {
		return 1
	}
	gain, peak := st.Gain, st.Peak
	if album && (st.AlbumGain != 0 || st.AlbumPeak != 0) {
		gain, peak = st.AlbumGain, st.AlbumPeak
	}
	return NormalizeGain(gain, peak)
}
