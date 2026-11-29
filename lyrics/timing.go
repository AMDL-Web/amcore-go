package lyrics

import (
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ResolveLines converts a parsed Document into playback-ready ResolvedLines for
// the requested language prefix (e.g. "zh", "en", "zh-Hans-CN"):
//   - Applies matching <translation type="replacement"> tracks in place (e.g.
//     Traditional -> Simplified Chinese) without duplicating them as translations.
//   - Attaches matching <translation> (falling back to inline x-translation) and
//     <transliteration> pronunciation (omitted when identical to the line text).
//   - Sorts lines stably by start time, fills missing end times (up to 6s or the
//     next line's start), and distributes word timings via SpreadWords where source
//     word timings are absent.
func ResolveLines(doc *Document, language string) []ResolvedLine {
	if doc == nil || len(doc.Lines) == 0 {
		return nil
	}

	replacements := selectLocalizedTrack(doc.Replacements, language)
	translations := selectLocalizedTrack(doc.Translations, language)
	var transliterations *LocalizedTrack
	if len(doc.Transliterations) > 0 {
		transliterations = &doc.Transliterations[0]
	}

	out := make([]ResolvedLine, 0, len(doc.Lines))
	for _, l := range doc.Lines {
		text := l.Text
		words := l.Words
		behind := l.Background

		if replacements != nil && l.Key != "" {
			if rep, ok := replacements.Lines[l.Key]; ok && rep.MainText != "" {
				text = rep.MainText
				words = rep.Words
				behind = rep.Background
			}
		}

		text = strings.TrimSpace(text)
		if text == "" {
			var b strings.Builder
			for _, w := range words {
				b.WriteString(w.Text)
			}
			text = strings.TrimSpace(b.String())
		}
		if text == "" {
			continue
		}

		tr := ""
		if translations != nil && l.Key != "" {
			if entry, ok := translations.Lines[l.Key]; ok {
				tr = entry.Text
			}
		}
		if tr == "" {
			tr = l.InlineTranslation
		}
		if strings.EqualFold(tr, text) {
			tr = ""
		}

		var pron string
		var pronounced []Word
		if transliterations != nil && l.Key != "" {
			if entry, ok := transliterations.Lines[l.Key]; ok {
				candidate := strings.TrimSpace(entry.MainText)
				if candidate != "" && !strings.EqualFold(candidate, text) {
					pron = candidate
					if len(entry.Words) > 0 {
						pronounced = append([]Word(nil), entry.Words...)
					}
				}
			}
		}

		rl := ResolvedLine{
			Key:           l.Key,
			Agent:         l.Agent,
			Other:         l.Other,
			At:            l.Start,
			End:           l.End,
			Text:          text,
			Translation:   tr,
			Pronunciation: pron,
			Sung:          len(words) > 0,
		}
		if len(words) > 0 {
			rl.Words = append([]Word(nil), words...)
		}
		if len(pronounced) > 0 {
			rl.Pronounced = pronounced
		}
		if len(behind) > 0 {
			rl.Behind = append([]Word(nil), behind...)
			for i := range rl.Behind {
				if rl.Behind[i].Start == 0 && rl.Behind[i].End == 0 {
					rl.Behind[i].Start = rl.At
					rl.Behind[i].End = rl.End
				}
			}
		}
		out = append(out, rl)
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].At < out[j].At })

	for i := range out {
		rl := &out[i]
		if rl.End <= rl.At {
			rl.End = rl.At + 6*time.Second
			if i+1 < len(out) {
				rl.End = min(rl.End, out[i+1].At)
			}
		}
		if len(rl.Words) == 0 {
			rl.Words = SpreadWords(rl.Text, rl.At, rl.End)
		}
		if len(rl.Pronounced) == 0 && rl.Pronunciation != "" {
			rl.Pronounced = SpreadWords(rl.Pronunciation, rl.At, rl.End)
		}
	}
	return out
}

// SpreadWords splits text into words—treating each Chinese, Japanese, or Korean
// character as an individual token—and distributes 85% of [start, end] among
// them proportionally to their rune lengths.
func SpreadWords(text string, start, end time.Duration) []Word {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range text {
		switch {
		case unicode.IsSpace(r):
			if cur.Len() > 0 {
				cur.WriteRune(' ')
				flush()
			}
		case isCJK(r):
			flush()
			tokens = append(tokens, string(r))
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	if len(tokens) == 0 {
		return nil
	}
	total := 0
	for _, tok := range tokens {
		total += utf8.RuneCountInString(strings.TrimSpace(tok))
	}
	span := time.Duration(float64(end-start) * 0.85)
	out := make([]Word, len(tokens))
	at := start
	for i, tok := range tokens {
		d := span * time.Duration(utf8.RuneCountInString(strings.TrimSpace(tok))) / time.Duration(max(total, 1))
		out[i] = Word{Text: tok, Start: at, End: at + d}
		at += d
	}
	return out
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// DetectLanguage returns "ja" when any lyric line contains Hiragana or Katakana
// (excluding the prolonged sound mark 'ー' and middle dot '・'), and "" otherwise.
// Useful for selecting Japanese font rendering over CJK Chinese defaults.
func DetectLanguage(lines []ResolvedLine) string {
	for _, l := range lines {
		for _, r := range l.Text {
			if unicode.In(r, unicode.Hiragana, unicode.Katakana) && r != 'ー' && r != '・' {
				return "ja"
			}
		}
	}
	return ""
}

// IsStill reports whether lines carry no timestamps (multiple lines all at 0).
func IsStill(lines []ResolvedLine) bool {
	return len(lines) > 1 && lines[len(lines)-1].At == 0
}

// IndexAt returns the index of the active lyric line at playback position pos,
// or -1 before the first line.
func IndexAt(lines []ResolvedLine, pos time.Duration) int {
	i := sort.Search(len(lines), func(i int) bool { return lines[i].At > pos })
	return i - 1
}
