package lyrics

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const wordTimedTTML = `<tt xmlns="http://www.w3.org/ns/ttml" xmlns:itunes="http://music.apple.com/lyric-ttml-internal" xmlns:ttm="http://www.w3.org/ns/ttml#metadata" itunes:timing="Word" xml:lang="ja"><head><metadata><iTunesMetadata xmlns="http://music.apple.com/lyric-ttml-internal"><translations><translation type="subtitle" xml:lang="en-US"><text for="L1">Hello there <span xmlns="http://www.w3.org/ns/ttml" ttm:role="x-bg">(hey)</span></text><text for="L2">same LINE</text></translation></translations><transliterations><transliteration xml:lang="ja-Latn"><text for="L1"><span begin="1.000" end="1.400">ko</span><span begin="1.400" end="1.800">n</span>  <span begin="1.800" end="2.200">ni</span></text><text for="L2"><span begin="3.000" end="3.500">Same</span> <span begin="3.500" end="4.000">line</span></text></transliteration></transliterations></iTunesMetadata></metadata></head><body><div><p begin="1.000" end="2.600" itunes:key="L1" ttm:agent="v1"><span begin="1.000" end="1.400">こ</span><span begin="1.400" end="1.800">ん</span> <span begin="1.800" end="2.200">に</span> <span ttm:role="x-bg"><span begin="2.200" end="2.600">(ハイ)</span></span></p><p begin="3.000" end="4.000" itunes:key="L2" ttm:agent="v1"><span begin="3.000" end="3.500">Same</span> <span begin="3.500" end="4.000">line</span></p></div></body></tt>`

// TestToLRCGoldenParity verifies 1:1 output parity with all amdl LRC/ELRC golden fixtures.
func TestToLRCGoldenParity(t *testing.T) {
	tests := []struct {
		name  string
		input string
		opts  LRCOptions
		want  string
	}{
		{
			name:  "line_timed",
			input: wordTimedTTML,
			opts:  LRCOptions{},
			want:  "[00:01.00]こん に (ハイ)\n[00:03.00]Same line",
		},
		{
			name:  "line_timed_extras",
			input: wordTimedTTML,
			opts:  LRCOptions{Translation: true, Pronunciation: true},
			want:  "[00:01.00]こん に (ハイ)\n[00:01.00]Hello there (hey)\n[00:01.00]kon ni\n[00:03.00]Same line",
		},
		{
			name:  "word_timed_extras",
			input: wordTimedTTML,
			opts:  LRCOptions{WordTiming: true, Translation: true, Pronunciation: true},
			want:  "[00:01.00]<00:01.00>こ<00:01.40>ん <00:01.80>に <00:02.20>(ハイ)<00:02.60>\n[00:01.00]Hello there (hey)\n[00:01.00]<00:01.00>ko<00:01.40>n <00:01.80>ni<00:02.20>\n[00:03.00]<00:03.00>Same <00:03.50>line<00:04.00>",
		},
		{
			name:  "word_timing_without_spans",
			input: `<tt xmlns:itunes="http://music.apple.com/lyric-ttml-internal" itunes:timing="Line"><body><div><p begin="00:05.120" itunes:key="L1">only lines</p></div></body></tt>`,
			opts:  LRCOptions{WordTiming: true},
			want:  "[00:05.12]only lines",
		},
		{
			name:  "word_no_paragraph_begin",
			input: `<tt xmlns="http://www.w3.org/ns/ttml" xmlns:itunes="http://music.apple.com/lyric-ttml-internal" itunes:timing="Word"><body><div><p itunes:key="L1"><span begin="20.626" end="20.942">初めて</span> <span begin="20.942" end="21.406">の</span></p></div></body></tt>`,
			opts:  LRCOptions{WordTiming: true},
			want:  "[00:20.62]<00:20.62>初めて <00:20.94>の<00:21.40>",
		},
		{
			name:  "time_formats",
			input: `<tt><body><div><p begin="01:02:03.456">hour</p><p begin="02:03.400">minute</p><p begin="4.050">second</p></div></body></tt>`,
			opts:  LRCOptions{},
			want:  "[62:03.45]hour\n[02:03.40]minute\n[00:04.05]second",
		},
		{
			name:  "timing_none",
			input: `<tt itunes:timing="None"><body><div><p>first line</p><p>second line</p></div></body></tt>`,
			opts:  LRCOptions{WordTiming: true},
			want:  "first line\nsecond line",
		},
		{
			name:  "plain_text_passthrough",
			input: "first line\nsecond line\n",
			opts:  LRCOptions{Translation: true},
			want:  "first line\nsecond line",
		},
		{
			name:  "text_attributes_and_escapes",
			input: `<tt><body><div><p begin="00:01.000" text="from attr"></p><p begin="00:02.000">hello <span>wide</span> &amp; clear</p></div></body></tt>`,
			opts:  LRCOptions{},
			want:  "[00:01.00]from attr\n[00:02.00]hello wide & clear",
		},
		{
			name:  "extras_from_text_attributes",
			input: `<tt><head><metadata><iTunesMetadata><translations><translation><text for="L1" text="translated"></text></translation></translations><transliterations><transliteration><text for="L1" text="uta"></text></transliteration></transliterations></iTunesMetadata></metadata></head><body><div><p begin="00:01.000" itunes:key="L1">歌</p></div></body></tt>`,
			opts:  LRCOptions{Translation: true, Pronunciation: true},
			want:  "[00:01.00]歌\n[00:01.00]translated\n[00:01.00]uta",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ToLRC(tt.input, tt.opts)
			if err != nil {
				t.Fatalf("ToLRC error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("ToLRC =\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestToLRCErrorsAndSidecar(t *testing.T) {
	if _, err := ToLRC(`<tt><body><div><p>no time</p></div></body></tt>`, LRCOptions{}); !errors.Is(err, ErrNoSyncLyrics) {
		t.Errorf("untimed lines err = %v, want ErrNoSyncLyrics", err)
	}
	if _, err := ToLRC(`<tt><body>`, LRCOptions{}); err == nil || !strings.Contains(err.Error(), "lyrics") {
		t.Errorf("malformed TTML err = %v", err)
	}

	untimed := `<tt xmlns="http://www.w3.org/ns/ttml" xmlns:itunes="http://music.apple.com/lyric-ttml-internal" itunes:timing="None"><body><div><p>first line</p></div></body></tt>`
	if got := TTMLSidecar(wordTimedTTML); got != wordTimedTTML {
		t.Errorf("TTMLSidecar(wordTimed) mismatch")
	}
	if got := TTMLSidecar(untimed); got != "" {
		t.Errorf("TTMLSidecar(untimed) = %q, want empty", got)
	}
	if got := TTMLSidecar("plain text"); got != "" {
		t.Errorf("TTMLSidecar(plain) = %q, want empty", got)
	}
}

func TestTTMLWordsBackgroundAndLanguageMatch(t *testing.T) {
	ttml := `<tt xmlns="http://www.w3.org/ns/ttml" itunes:timing="Word"><head><metadata><iTunesMetadata><songwriters><songwriter>Alice</songwriter><songwriter>Bob</songwriter></songwriters><translations><translation type="subtitle" xml:lang="zh-Hans"><text for="L1">你好 世界</text></translation><translation type="subtitle" xml:lang="fr-FR"><text for="L1">Bonjour</text></translation></translations></iTunesMetadata></metadata></head><body><div><p begin="1.5" end="3.000" itunes:key="L1"><span begin="1.5" end="2.0">Hello</span> <span begin="2.0" end="3.0">world</span><span ttm:role="x-bg"><span begin="2.5" end="2.9">(yeah)</span></span></p><p begin="1:02.25" end="1:04">Line &amp; two</p></div></body></tt>`

	doc, err := ParseTTML(ttml)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(doc.Songwriters, []string{"Alice", "Bob"}) {
		t.Errorf("Songwriters = %q", doc.Songwriters)
	}

	zh := ResolveLines(doc, "zh")
	if len(zh) != 2 {
		t.Fatalf("len(zh) = %d", len(zh))
	}
	l := zh[0]
	if l.At != 1500*time.Millisecond || l.End != 3000*time.Millisecond || l.Translation != "你好 世界" {
		t.Errorf("first line = %+v", l)
	}
	var texts []string
	for _, w := range l.Words {
		texts = append(texts, w.Text)
	}
	if !slices.Equal(texts, []string{"Hello ", "world"}) {
		t.Errorf("words = %q", texts)
	}
	if l.Text != "Hello world" || len(l.Behind) != 1 || l.Behind[0] != (Word{Start: 2500 * time.Millisecond, End: 2900 * time.Millisecond, Text: "yeah"}) {
		t.Errorf("main/behind = %q / %+v", l.Text, l.Behind)
	}
	if zh[1].At != 62250*time.Millisecond || zh[1].Text != "Line & two" {
		t.Errorf("second line = %+v", zh[1])
	}

	// Language filtering picks French when requested, and nothing for English.
	if fr := ResolveLines(doc, "fr"); fr[0].Translation != "Bonjour" {
		t.Errorf("fr translation = %q, want Bonjour", fr[0].Translation)
	}
	if en := ResolveLines(doc, "en"); en[0].Translation != "" {
		t.Errorf("en translation = %q, want empty", en[0].Translation)
	}
	// FormatLRC respects xml:lang filter too.
	frLRC, err := FormatLRC(doc, LRCOptions{Translation: true, Language: "fr"})
	if err != nil || !strings.Contains(frLRC, "[00:01.50]Bonjour") || strings.Contains(frLRC, "你好") {
		t.Errorf("FormatLRC(fr) = %q, %v", frLRC, err)
	}
}

func TestTTMLDuetSingersAndBackingOnlyLine(t *testing.T) {
	ttml := `<tt><head><metadata><ttm:agent type="person" xml:id="v1"/><ttm:agent type="person" xml:id="v2"/><ttm:agent type="group" xml:id="v1000"/></metadata></head><body><div>` +
		`<p begin="1" end="2" ttm:agent="v1"><span begin="1" end="2">Mine</span></p>` +
		`<p begin="3" end="4" ttm:agent="v2"><span begin="3" end="4">Yours</span></p>` +
		`<p begin="5" end="6" ttm:agent="v1000"><span begin="5" end="6">Ours</span></p>` +
		`<p begin="7" end="8" ttm:agent="v1"><span ttm:role="x-bg"><span begin="7" end="7.5">(Ooh</span> <span begin="7.5" end="8">ooh)</span></span></p>` +
		`</div></body></tt>`
	doc, err := ParseTTML(ttml)
	if err != nil {
		t.Fatal(err)
	}
	lines := ResolveLines(doc, "en")
	if len(lines) != 4 {
		t.Fatalf("len(lines) = %d", len(lines))
	}
	var other []bool
	for _, l := range lines {
		other = append(other, l.Other)
	}
	if !slices.Equal(other, []bool{false, true, false, false}) {
		t.Errorf("other = %v, want [false true false false]", other)
	}
	if l := lines[3]; l.Text != "(Ooh ooh)" || len(l.Words) != 2 || len(l.Behind) != 0 {
		t.Errorf("backing-only line = %+v", l)
	}
}

func TestTTMLPronunciation(t *testing.T) {
	ns := ` xmlns="http://www.w3.org/ns/ttml"`
	ttml := `<tt itunes:timing="Word" xml:lang="ja"><head><metadata><iTunesMetadata>` +
		`<translations><translation type="subtitle" xml:lang="en-US"><text for="L1">At the station at dawn</text></translation></translations>` +
		`<transliterations><transliteration xml:lang="ja-Latn">` +
		`<text for="L1"><span begin="1" end="1.4"` + ns + `>yo</span><span begin="1.4" end="2"` + ns + `>ake</span> <span begin="2" end="2.2"` + ns + `>no</span> <span begin="2.2" end="3"` + ns + `>eki</span> <span xmlns:ttm="http://www.w3.org/ns/ttml#metadata" ttm:role="x-bg"` + ns + `><span begin="3" end="3.5">(kaze)</span></span></text>` +
		`<text for="L2">shiroi iki</text>` +
		`<text for="L3"><span begin="7" end="8"` + ns + `>Stay </span><span begin="8" end="9"` + ns + `>here</span></text>` +
		`</transliteration></transliterations></iTunesMetadata></metadata></head><body><div>` +
		`<p begin="1" end="3.5" itunes:key="L1"><span begin="1" end="1.4">夜</span><span begin="1.4" end="2">明け</span><span begin="2" end="2.2">の</span><span begin="2.2" end="3">駅</span><span ttm:role="x-bg"><span begin="3" end="3.5">(風)</span></span></p>` +
		`<p begin="4" end="6" itunes:key="L2">白い息</p>` +
		`<p begin="7" end="9" itunes:key="L3"><span begin="7" end="8">Stay</span> <span begin="8" end="9">here</span></p>` +
		`<p begin="10" end="12" itunes:key="L4">朝が来る</p>` +
		`</div></body></tt>`
	doc, err := ParseTTML(ttml)
	if err != nil {
		t.Fatal(err)
	}
	lines := ResolveLines(doc, "en")
	if len(lines) != 4 {
		t.Fatalf("len(lines) = %d", len(lines))
	}
	wantPron := []Word{
		{Start: 1000 * time.Millisecond, End: 1400 * time.Millisecond, Text: "yo"},
		{Start: 1400 * time.Millisecond, End: 2000 * time.Millisecond, Text: "ake "},
		{Start: 2000 * time.Millisecond, End: 2200 * time.Millisecond, Text: "no "},
		{Start: 2200 * time.Millisecond, End: 3000 * time.Millisecond, Text: "eki"},
	}
	if l := lines[0]; l.Pronunciation != "yoake no eki" || !slices.Equal(l.Pronounced, wantPron) || l.Translation != "At the station at dawn" {
		t.Errorf("word-timed pron = %q %+v tr=%q", l.Pronunciation, l.Pronounced, l.Translation)
	}
	// Line 2 has untimed transliteration: SpreadWords populates Pronounced.
	if l := lines[1]; l.Pronunciation != "shiroi iki" || len(l.Pronounced) != 2 {
		t.Errorf("line-timed pron = %q %+v", l.Pronunciation, l.Pronounced)
	}
	// Line 3 ("Stay here") matches original text: pronunciation suppressed.
	if l := lines[2]; l.Pronunciation != "" || len(l.Pronounced) != 0 {
		t.Errorf("duplicate pron not suppressed: %q %+v", l.Pronunciation, l.Pronounced)
	}
}

// Regression test for amdl bug: <translation type="replacement" xml:lang="zh-Hans">
// is a Simplified Chinese script replacement, NEVER a duplicate translation!
func TestTTMLReplacementNeverMisclassifiedAsTranslation(t *testing.T) {
	ns := ` xmlns="http://www.w3.org/ns/ttml"`
	ttml := `<tt itunes:timing="Word" xml:lang="zh-Hant"><head><metadata><iTunesMetadata>` +
		`<translations><translation type="replacement" xml:lang="zh-Hans">` +
		`<text for="L1"><span begin="1" end="2"` + ns + `>风</span><span begin="2" end="3"` + ns + `>铃</span></text>` +
		`</translation></translations></iTunesMetadata></metadata></head><body><div>` +
		`<p begin="1" end="3" itunes:key="L1"><span begin="1" end="2">風</span><span begin="2" end="3">鈴</span></p>` +
		`<p begin="4" end="6" itunes:key="L2">窗外</p>` +
		`</div></body></tt>`

	doc, err := ParseTTML(ttml)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Translations) != 0 || len(doc.Replacements) != 1 {
		t.Fatalf("Translations=%d Replacements=%d, want 0 and 1", len(doc.Translations), len(doc.Replacements))
	}

	// In FormatLRC with Translation:true, replacement must NOT appear as a duplicate translation line!
	lrcDefault, err := FormatLRC(doc, LRCOptions{Translation: true})
	if err != nil {
		t.Fatal(err)
	}
	if lrcDefault != "[00:01.00]風鈴\n[00:04.00]窗外" {
		t.Errorf("FormatLRC(Translation:true) emitted replacement as duplicate translation:\n%s", lrcDefault)
	}

	// With ApplyReplacements:true + Language:"zh", L1 is replaced in place cleanly.
	lrcSimplified, err := FormatLRC(doc, LRCOptions{WordTiming: true, Translation: true, Language: "zh", ApplyReplacements: true})
	if err != nil {
		t.Fatal(err)
	}
	if lrcSimplified != "[00:01.00]<00:01.00>风<00:02.00>铃<00:03.00>\n[00:04.00]窗外" {
		t.Errorf("FormatLRC(ApplyReplacements) =\n%s", lrcSimplified)
	}

	// ResolveLines("zh") substitutes L1 in place and leaves Translation empty; ResolveLines("en") keeps Traditional.
	zh := ResolveLines(doc, "zh")
	wantWords := []Word{{Start: time.Second, End: 2 * time.Second, Text: "风"}, {Start: 2 * time.Second, End: 3 * time.Second, Text: "铃"}}
	if zh[0].Text != "风铃" || !slices.Equal(zh[0].Words, wantWords) || zh[0].Translation != "" {
		t.Errorf("ResolveLines(zh)[0] = %+v", zh[0])
	}
	if en := ResolveLines(doc, "en"); en[0].Text != "風鈴" {
		t.Errorf("ResolveLines(en)[0].Text = %q, want 風鈴", en[0].Text)
	}
}

// Regression test for inline <span ttm:role="x-translation"> (InkCitrus format):
// must be extracted as translation and NEVER concatenated into the main lyric line.
func TestInlineXTranslation(t *testing.T) {
	ttml := `<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttm="http://www.w3.org/ns/ttml#metadata"><body><div>` +
		`<p begin="1.0" end="3.0"><span begin="1.0" end="2.0">Hello</span> <span begin="2.0" end="3.0">world</span><span ttm:role="x-translation">你好世界</span></p>` +
		`</div></body></tt>`
	doc, err := ParseTTML(ttml)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Lines) != 1 {
		t.Fatalf("len(Lines) = %d", len(doc.Lines))
	}
	if l := doc.Lines[0]; l.Text != "Hello world" || l.FullText != "Hello world" || l.InlineTranslation != "你好世界" {
		t.Errorf("inline x-translation polluted main line: %+v", l)
	}
	lrc, err := FormatLRC(doc, LRCOptions{WordTiming: true, Translation: true})
	if err != nil {
		t.Fatal(err)
	}
	want := "[00:01.00]<00:01.00>Hello <00:02.00>world<00:03.00>\n[00:01.00]你好世界"
	if lrc != want {
		t.Errorf("FormatLRC =\n%s\nwant:\n%s", lrc, want)
	}
	resolved := ResolveLines(doc, "zh")
	if resolved[0].Text != "Hello world" || resolved[0].Translation != "你好世界" {
		t.Errorf("ResolveLines = %+v", resolved[0])
	}
}

func TestTimingHelpers(t *testing.T) {
	// SpreadWords CJK + Latin
	w := SpreadWords("我爱 you all", 0, 10*time.Second)
	var got []string
	for _, x := range w {
		got = append(got, x.Text)
	}
	if !slices.Equal(got, []string{"我", "爱", "you ", "all"}) {
		t.Fatalf("SpreadWords = %q", got)
	}
	if w[0].Start != 0 || w[3].End > 10*time.Second || w[1].Start != w[0].End {
		t.Errorf("SpreadWords times = %+v", w)
	}

	// DetectLanguage
	for _, tc := range []struct {
		lines []ResolvedLine
		want  string
	}{
		{[]ResolvedLine{{Text: "春日影"}, {Text: "悴んだ心 ふるえる眼差し"}}, "ja"},
		{[]ResolvedLine{{Text: "カタカナだけ"}}, "ja"},
		{[]ResolvedLine{{Text: "春日影"}, {Text: "我想要的只是"}}, ""},
		{[]ResolvedLine{{Text: "Hello ・ world ー"}}, ""},
		{nil, ""},
	} {
		if got := DetectLanguage(tc.lines); got != tc.want {
			t.Errorf("DetectLanguage(%v) = %q, want %q", tc.lines, got, tc.want)
		}
	}

	// IndexAt & IsStill
	timed := []ResolvedLine{
		{At: time.Second, Text: "a"},
		{At: 30540 * time.Millisecond, Text: "b"},
		{At: 34165 * time.Millisecond, Text: "c"},
	}
	if IndexAt(timed, 33*time.Second) != 1 || IndexAt(timed, 0) != -1 {
		t.Errorf("IndexAt unexpected")
	}
	if IsStill(timed) {
		t.Error("timed lines reported as still")
	}
	if !IsStill([]ResolvedLine{{Text: "a"}, {Text: "b"}}) {
		t.Error("untimed lines not reported as still")
	}

	// ParseTimestamp edge cases
	for raw, want := range map[string]time.Duration{
		"1500ms":       1500 * time.Millisecond,
		"1.5s":         1500 * time.Millisecond,
		"01:02.25":     62250 * time.Millisecond,
		"01:02:03.456": time.Hour + 2*time.Minute + 3*time.Second + 456*time.Millisecond,
		"4":            4 * time.Second,
	} {
		got, err := ParseTimestamp(raw)
		if err != nil || got != want {
			t.Errorf("ParseTimestamp(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
}
