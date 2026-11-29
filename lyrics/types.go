// Package lyrics parses Apple Music TTML (and plain-text) lyrics into a
// structured AST, renders LRC and word-level enhanced LRC (ELRC), and provides
// player-side timing/language helpers.
package lyrics

import (
	"errors"
	"time"
)

// TimingMode describes the synchronization granularity declared by a TTML document.
type TimingMode string

const (
	// TimingWord indicates syllable- or word-level timing (itunes:timing="Word").
	TimingWord TimingMode = "word"
	// TimingLine indicates line-level timing (itunes:timing="Line").
	TimingLine TimingMode = "line"
	// TimingNone indicates untimed lyrics (itunes:timing="None" or plain text).
	TimingNone TimingMode = "none"
)

var (
	// ErrEmptyDocument is returned when a TTML document has no root XML element.
	ErrEmptyDocument = errors.New("lyrics: empty document")

	// ErrNoSyncLyrics is returned when a timed TTML document contains a line with
	// no begin timestamp on either the paragraph or its child spans.
	ErrNoSyncLyrics = errors.New("no synchronised lyrics")
)

// Agent is a vocalist or group declared in TTML <head> via <ttm:agent>.
type Agent struct {
	ID   string // xml:id (e.g. "v1", "v2", "v1000")
	Type string // "person", "group", "other", etc.
}

// Word is a single timed word, syllable, or CJK character.
// Text preserves trailing inter-word spacing (trimmed on the final word of a list).
type Word struct {
	Start time.Duration
	End   time.Duration
	Text  string
}

// TextSegment preserves inline text and timed <span> elements in document order,
// allowing lossless LRC/ELRC formatting while keeping Line.Words and Line.Background
// cleanly separated for player UIs.
type TextSegment struct {
	Text       string
	Start      time.Duration
	End        time.Duration
	HasBegin   bool
	HasEnd     bool
	Background bool
}

// LocalizedLine holds one line entry (<text for="L1">) inside a <translation>
// or <transliteration> track.
type LocalizedLine struct {
	// Text is the collapsed full text (including background vocals) for LRC rendering.
	Text string
	// MainText is the collapsed text excluding ttm:role="x-bg" background vocals.
	MainText string
	// Words are timed main-vocal words (or backing words if backing-only).
	Words []Word
	// Background holds unbracketed background-vocal words when main text is present.
	Background []Word
	// Segments preserves inline timed spans and whitespace for ELRC rendering.
	Segments []TextSegment
}

// LocalizedTrack is one <translation> or <transliteration> block from <head>.
type LocalizedTrack struct {
	Lang  string                   // xml:lang or lang attribute (e.g. "en-US", "zh-Hans", "ja-Latn")
	Type  string                   // type attribute (e.g. "subtitle", "replacement", "")
	Lines map[string]LocalizedLine // keyed by the <text for="..."> line key
}

// Line is a single parsed <p> lyric line from TTML <body> (or a line of plain text).
type Line struct {
	Key   string // itunes:key (e.g. "L1")
	Agent string // ttm:agent (e.g. "v1")
	// Other reports whether this line is sung by a duet partner (a person agent
	// other than the first person agent; group agents such as choruses are false).
	Other    bool
	Start    time.Duration
	End      time.Duration
	HasBegin bool
	HasEnd   bool
	// Text is the main lyric text (excludes inline x-translation; excludes x-bg
	// when main vocals exist, and retains x-bg text for backing-only lines).
	Text string
	// FullText is the complete line text including x-bg vocals (excluding inline
	// x-translation), matching LRC line output.
	FullText string
	// Words holds explicitly timed main-vocal words (or backing words on a backing-only line).
	Words []Word
	// Sung is true when Words came from explicit source word timings rather than SpreadWords.
	Sung bool
	// Background holds unbracketed backing-vocal words (ttm:role="x-bg") when main text exists.
	Background []Word
	// InlineTranslation holds text extracted from inline <span ttm:role="x-translation">
	// without concatenating it into Text or FullText.
	InlineTranslation string
	// Segments preserves the full inline span/text sequence (excluding inline x-translation)
	// for 1:1 ELRC formatting.
	Segments []TextSegment
}

// Document is the complete parsed representation of an Apple Music TTML or
// plain-text lyrics document.
type Document struct {
	Timing           TimingMode
	Language         string           // root xml:lang attribute
	Agents           []Agent          // <ttm:agent> declarations from <head>
	Songwriters      []string         // <songwriter> entries from <head>
	Lines            []Line           // lyric lines from <body>
	Translations     []LocalizedTrack // <translation> tracks with type != "replacement"
	Replacements     []LocalizedTrack // <translation type="replacement"> script-replacement tracks
	Transliterations []LocalizedTrack // <transliteration> romanization/pronunciation tracks
	PlainText        bool             // true when the input was bare plain text (not XML)
	RawPlainText     string           // trimmed raw text when PlainText is true
}

// ResolvedLine is a playback-ready lyric line with language-specific
// replacements, translation, pronunciation, filled end times, and word timings
// (falling back to SpreadWords when source word timings are absent).
type ResolvedLine struct {
	Key           string
	Agent         string
	Other         bool
	At            time.Duration
	End           time.Duration
	Text          string
	Translation   string
	Pronunciation string
	Words         []Word
	Pronounced    []Word
	Behind        []Word
	Sung          bool
}

// LRCOptions controls how FormatLRC and ToLRC render a lyrics document.
type LRCOptions struct {
	// WordTiming emits <mm:ss.cc> enhanced LRC tags when a line has word spans.
	WordTiming bool
	// Translation appends a matching translation line under each lyric line
	// (omitted when it matches the lyric line case-insensitively).
	Translation bool
	// Pronunciation appends a matching transliteration/romanization line under
	// each lyric line (omitted when it matches the lyric line case-insensitively).
	Pronunciation bool
	// Language optionally filters <translation> and <translation type="replacement">
	// tracks by xml:lang prefix (e.g. "zh", "en"). Empty selects the first track.
	Language string
	// ScriptLanguage optionally filters <transliteration> tracks by xml:lang prefix.
	// Empty selects the first track.
	ScriptLanguage string
	// ApplyReplacements substitutes matching <translation type="replacement"> tracks
	// (such as Traditional -> Simplified Chinese) in place of the original line text.
	// Note that type="replacement" tracks are never emitted as duplicate translations
	// regardless of this setting.
	ApplyReplacements bool
}
