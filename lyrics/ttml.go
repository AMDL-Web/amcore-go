package lyrics

import (
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

const (
	appleLyricsNS = "http://music.apple.com/lyric-ttml-internal"
	ttmlMetaNS    = "http://www.w3.org/ns/ttml#metadata"
	xmlNS         = "http://www.w3.org/XML/1998/namespace"
)

// IsTTML reports whether raw looks like an XML/TTML document rather than bare plain text.
func IsTTML(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "<")
}

// TTMLSidecar returns raw when it is a timed TTML document suitable for writing
// as a .ttml sidecar, or "" when raw is bare plain text or untimed TTML
// (itunes:timing="None").
func TTMLSidecar(raw string) string {
	if !IsTTML(raw) {
		return ""
	}
	doc, err := ParseTTML(raw)
	if err == nil && doc != nil && doc.Timing == TimingNone {
		return ""
	}
	return raw
}

// ParseTimestamp parses a TTML timestamp ("1.5", "1.5s", "1500ms", "01:02.25",
// "01:02:03.456", or integer seconds) into a time.Duration without float drift.
func ParseTimestamp(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("lyrics: empty timestamp")
	}
	if strings.HasSuffix(s, "ms") {
		num := strings.TrimSpace(strings.TrimSuffix(s, "ms"))
		return parseScaledDecimal(num, time.Millisecond)
	}
	s = strings.TrimSuffix(s, "s")
	parts := strings.Split(s, ":")
	if len(parts) > 3 {
		return 0, fmt.Errorf("lyrics: invalid timestamp %q", raw)
	}
	var hours, minutes int64
	if len(parts) == 3 {
		var err error
		hours, err = parseNonNegInt(parts[0])
		if err != nil {
			return 0, fmt.Errorf("lyrics: invalid timestamp %q", raw)
		}
		minutes, err = parseNonNegInt(parts[1])
		if err != nil {
			return 0, fmt.Errorf("lyrics: invalid timestamp %q", raw)
		}
	} else if len(parts) == 2 {
		var err error
		minutes, err = parseNonNegInt(parts[0])
		if err != nil {
			return 0, fmt.Errorf("lyrics: invalid timestamp %q", raw)
		}
	}
	secDur, err := parseScaledDecimal(parts[len(parts)-1], time.Second)
	if err != nil {
		return 0, fmt.Errorf("lyrics: invalid timestamp %q", raw)
	}
	return time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute + secDur, nil
}

func parseNonNegInt(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty integer")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid integer %q", raw)
	}
	return n, nil
}

func parseScaledDecimal(raw string, unit time.Duration) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty decimal")
	}
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	var whole int64
	if intPart != "" {
		var err error
		whole, err = parseNonNegInt(intPart)
		if err != nil {
			return 0, err
		}
	} else if !hasDot {
		return 0, fmt.Errorf("empty decimal")
	}
	var frac time.Duration
	if hasDot && fracPart != "" {
		// Validate all digits and scale to nanoseconds within unit.
		for _, r := range fracPart {
			if r < '0' || r > '9' {
				return 0, fmt.Errorf("invalid fractional digits %q", fracPart)
			}
		}
		scale := int64(unit)
		for i := 0; i < len(fracPart) && scale >= 10; i++ {
			scale /= 10
			frac += time.Duration(int64(fracPart[i]-'0') * scale)
		}
	}
	return time.Duration(whole)*unit + frac, nil
}

// ParseTTML parses an Apple Music TTML XML document (or bare plain-text lyrics)
// into a structured Document AST using Go's strict encoding/xml decoder.
func ParseTTML(raw string) (*Document, error) {
	if !IsTTML(raw) {
		trimmed := strings.TrimSpace(raw)
		doc := &Document{
			Timing:       TimingNone,
			PlainText:    true,
			RawPlainText: trimmed,
		}
		if trimmed != "" {
			for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
				if t := strings.TrimSpace(line); t != "" {
					doc.Lines = append(doc.Lines, Line{Text: t, FullText: t})
				}
			}
		}
		return doc, nil
	}

	root, err := parseXMLTree(raw)
	if err != nil {
		return nil, fmt.Errorf("parse lyrics TTML: %w", err)
	}
	if root == nil {
		return nil, fmt.Errorf("parse lyrics TTML: %w", ErrEmptyDocument)
	}

	doc := &Document{
		Timing:   parseTimingMode(xmlAttr(root, "itunes:timing", "timing")),
		Language: xmlAttr(root, "xml:lang", "lang"),
	}

	// Extract <head> metadata: agents, songwriters, translations, replacements, transliterations.
	for _, agentNode := range findXMLNodes(root, "agent") {
		if id := xmlAttr(agentNode, "xml:id", "id"); id != "" {
			doc.Agents = append(doc.Agents, Agent{
				ID:   id,
				Type: xmlAttr(agentNode, "type"),
			})
		}
	}
	for _, swNode := range findXMLNodes(root, "songwriter") {
		if name := collapseSpace(nodeRawText(swNode)); name != "" {
			doc.Songwriters = append(doc.Songwriters, name)
		}
	}

	for _, trGroup := range findXMLNodes(root, "translations") {
		for _, trNode := range findXMLNodes(trGroup, "translation") {
			track, err := parseLocalizedTrack(trNode)
			if err != nil {
				return nil, err
			}
			if len(track.Lines) == 0 {
				continue
			}
			if strings.EqualFold(track.Type, "replacement") {
				doc.Replacements = append(doc.Replacements, track)
			} else {
				doc.Translations = append(doc.Translations, track)
			}
		}
	}

	for _, tlGroup := range findXMLNodes(root, "transliterations") {
		for _, tlNode := range findXMLNodes(tlGroup, "transliteration") {
			track, err := parseLocalizedTrack(tlNode)
			if err != nil {
				return nil, err
			}
			if len(track.Lines) == 0 {
				continue
			}
			doc.Transliterations = append(doc.Transliterations, track)
		}
	}

	// Build duet singer classifier from <ttm:agent> declarations.
	singers := newSingerTracker(doc.Agents)

	// Extract <body> paragraphs.
	var anyTimed bool
	var anyWordTimed bool
	for _, p := range bodyParagraphs(root) {
		line, err := parseParagraph(p, singers)
		if err != nil {
			return nil, err
		}
		if line.FullText == "" && line.Text == "" && len(line.Words) == 0 {
			continue
		}
		if line.HasBegin {
			anyTimed = true
		}
		if line.Sung {
			anyWordTimed = true
		}
		doc.Lines = append(doc.Lines, line)
	}

	// Infer timing mode if not explicitly declared on <tt>.
	if doc.Timing == "" {
		switch {
		case anyWordTimed:
			doc.Timing = TimingWord
		case anyTimed:
			doc.Timing = TimingLine
		default:
			doc.Timing = TimingLine
		}
	}

	return doc, nil
}

func parseTimingMode(v string) TimingMode {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "word":
		return TimingWord
	case "line":
		return TimingLine
	case "none":
		return TimingNone
	default:
		return ""
	}
}

func parseLocalizedTrack(node *xmlNode) (LocalizedTrack, error) {
	track := LocalizedTrack{
		Lang:  xmlAttr(node, "xml:lang", "lang"),
		Type:  xmlAttr(node, "type"),
		Lines: make(map[string]LocalizedLine),
	}
	for _, textNode := range findXMLNodes(node, "text") {
		key := xmlAttr(textNode, "for", "itunes:for")
		if key == "" {
			continue
		}
		if _, exists := track.Lines[key]; exists {
			continue
		}
		parsed, err := extractInlineContent(textNode)
		if err != nil {
			return LocalizedTrack{}, err
		}
		track.Lines[key] = LocalizedLine{
			Text:       parsed.fullText,
			MainText:   parsed.mainText,
			Words:      parsed.words,
			Background: parsed.background,
			Segments:   parsed.segments,
		}
	}
	return track, nil
}

type singerTracker struct {
	first  string
	groups map[string]bool
}

func newSingerTracker(agents []Agent) *singerTracker {
	st := &singerTracker{groups: make(map[string]bool)}
	for _, a := range agents {
		switch {
		case a.ID == "":
		case !strings.EqualFold(a.Type, "person"):
			st.groups[a.ID] = true
		case st.first == "":
			st.first = a.ID
		}
	}
	return st
}

func (s *singerTracker) isOther(agent string) bool {
	if s.first == "" && agent != "" {
		s.first = agent
	}
	return agent != "" && s.first != "" && agent != s.first && !s.groups[agent]
}

func parseParagraph(p *xmlNode, singers *singerTracker) (Line, error) {
	parsed, err := extractInlineContent(p)
	if err != nil {
		return Line{}, err
	}

	line := Line{
		Key:               xmlAttr(p, "itunes:key", "key"),
		Agent:             xmlAttr(p, "ttm:agent", "agent"),
		Text:              parsed.mainText,
		FullText:          parsed.fullText,
		Words:             parsed.words,
		Sung:              len(parsed.words) > 0,
		Background:        parsed.background,
		InlineTranslation: parsed.inlineTranslation,
		Segments:          parsed.segments,
	}
	line.Other = singers.isOther(line.Agent)

	if beginStr := xmlAttr(p, "begin"); beginStr != "" {
		d, err := ParseTimestamp(beginStr)
		if err != nil {
			return Line{}, err
		}
		line.Start = d
		line.HasBegin = true
	} else {
		// Fall back to the first timed span's begin timestamp when <p> omits begin.
		for _, seg := range line.Segments {
			if seg.HasBegin {
				line.Start = seg.Start
				line.HasBegin = true
				break
			}
		}
	}

	if endStr := xmlAttr(p, "end"); endStr != "" {
		d, err := ParseTimestamp(endStr)
		if err != nil {
			return Line{}, err
		}
		line.End = d
		line.HasEnd = true
	}

	// Background words without explicit timestamps inherit the line's interval.
	for i := range line.Background {
		if line.Background[i].Start == 0 && line.Background[i].End == 0 {
			line.Background[i].Start = line.Start
			line.Background[i].End = line.End
		}
	}

	return line, nil
}

type inlineResult struct {
	mainText          string
	fullText          string
	words             []Word
	background        []Word
	inlineTranslation string
	segments          []TextSegment
}

func extractInlineContent(node *xmlNode) (inlineResult, error) {
	if textAttr := xmlAttr(node, "text"); textAttr != "" {
		collapsed := collapseSpace(textAttr)
		return inlineResult{
			mainText: collapsed,
			fullText: collapsed,
			segments: []TextSegment{{Text: textAttr}},
		}, nil
	}

	var res inlineResult
	var mainBuf strings.Builder
	var fullBuf strings.Builder
	var mainWords []Word
	var bgWords []Word

	appendSpaceToLast := func(words []Word, s string) {
		if len(words) > 0 && hasWhitespace(s) && !strings.HasSuffix(words[len(words)-1].Text, " ") {
			words[len(words)-1].Text += " "
		}
	}

	var walk func(n *xmlNode, inBg bool) error
	walk = func(n *xmlNode, inBg bool) error {
		for _, item := range n.content {
			child := item.node
			if child == nil {
				if inBg {
					fullBuf.WriteString(item.text)
					appendSpaceToLast(bgWords, item.text)
				} else {
					mainBuf.WriteString(item.text)
					fullBuf.WriteString(item.text)
					appendSpaceToLast(mainWords, item.text)
				}
				res.segments = append(res.segments, TextSegment{
					Text:       item.text,
					Background: inBg,
				})
				continue
			}

			role := strings.ToLower(xmlAttr(child, "ttm:role", "role"))
			if role == "x-translation" {
				if tr := collapseSpace(preferredXMLText(child)); tr != "" {
					if res.inlineTranslation == "" {
						res.inlineTranslation = tr
					} else {
						res.inlineTranslation += " " + tr
					}
				}
				continue
			}

			childBg := inBg || role == "x-bg"
			beginStr := xmlAttr(child, "begin")
			if child.tag == "span" && beginStr != "" && !hasTimedChildSpan(child) {
				start, err := ParseTimestamp(beginStr)
				if err != nil {
					return err
				}
				var end time.Duration
				hasEnd := false
				if endStr := xmlAttr(child, "end"); endStr != "" {
					end, err = ParseTimestamp(endStr)
					if err != nil {
						return err
					}
					hasEnd = true
				}
				txt := preferredXMLText(child)
				fullBuf.WriteString(txt)
				if childBg {
					bgWords = append(bgWords, Word{Start: start, End: end, Text: txt})
				} else {
					mainBuf.WriteString(txt)
					mainWords = append(mainWords, Word{Start: start, End: end, Text: txt})
				}
				res.segments = append(res.segments, TextSegment{
					Text:       txt,
					Start:      start,
					End:        end,
					HasBegin:   true,
					HasEnd:     hasEnd,
					Background: childBg,
				})
				continue
			}

			// Untimed background container with no timed child spans: preserve as one untimed background word.
			if role == "x-bg" && !hasTimedChildSpan(child) {
				txt := preferredXMLText(child)
				fullBuf.WriteString(txt)
				if clean := collapseSpace(txt); clean != "" {
					bgWords = append(bgWords, Word{Text: clean})
				}
				res.segments = append(res.segments, TextSegment{
					Text:       txt,
					Background: true,
				})
				continue
			}

			if err := walk(child, childBg); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(node, false); err != nil {
		return inlineResult{}, err
	}

	trimTrailingWordSpace(mainWords)
	trimTrailingWordSpace(bgWords)

	res.fullText = collapseSpace(fullBuf.String())
	mainCollapsed := collapseSpace(mainBuf.String())
	if mainCollapsed == "" {
		// A line of nothing but backing vocals stays the line itself, brackets intact.
		res.mainText = res.fullText
		res.words = bgWords
		res.background = nil
	} else {
		res.mainText = mainCollapsed
		res.words = mainWords
		res.background = unbracketWords(bgWords)
	}
	return res, nil
}

func hasTimedChildSpan(node *xmlNode) bool {
	for _, child := range node.children {
		if child.tag == "span" && xmlAttr(child, "begin") != "" {
			return true
		}
		if hasTimedChildSpan(child) {
			return true
		}
	}
	return false
}

func trimTrailingWordSpace(words []Word) {
	if len(words) == 0 {
		return
	}
	words[len(words)-1].Text = strings.TrimRight(words[len(words)-1].Text, " \t\r\n")
}

func unbracketWords(words []Word) []Word {
	if len(words) == 0 {
		return nil
	}
	out := make([]Word, len(words))
	copy(out, words)
	out[0].Text = strings.TrimLeft(out[0].Text, "(（")
	out[len(out)-1].Text = strings.TrimRight(out[len(out)-1].Text, ")）")
	return out
}

func hasWhitespace(s string) bool {
	return strings.ContainsAny(s, " \t\r\n")
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// --- Minimal strict XML DOM backed by encoding/xml ---

type xmlNode struct {
	tag      string
	attrs    map[string]string
	content  []xmlContent
	children []*xmlNode
}

type xmlContent struct {
	text string
	node *xmlNode
}

func parseXMLTree(raw string) (*xmlNode, error) {
	decoder := xml.NewDecoder(strings.NewReader(raw))
	var stack []*xmlNode
	var root *xmlNode
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch tok := token.(type) {
		case xml.StartElement:
			node := &xmlNode{tag: tok.Name.Local, attrs: make(map[string]string, len(tok.Attr))}
			for _, a := range tok.Attr {
				name := a.Name.Local
				if a.Name.Space != "" {
					name = a.Name.Space + ":" + a.Name.Local
				}
				node.attrs[name] = a.Value
			}
			if len(stack) == 0 {
				root = node
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
				parent.content = append(parent.content, xmlContent{node: node})
			}
			stack = append(stack, node)
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].content = append(stack[len(stack)-1].content, xmlContent{text: string(tok)})
			}
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if len(stack) != 0 {
		return nil, fmt.Errorf("unclosed XML elements")
	}
	return root, nil
}

func bodyParagraphs(root *xmlNode) []*xmlNode {
	var out []*xmlNode
	var walk func(n *xmlNode, inBody bool)
	walk = func(n *xmlNode, inBody bool) {
		if n == nil {
			return
		}
		if n.tag == "body" {
			inBody = true
		}
		if inBody && n.tag == "p" {
			out = append(out, n)
			return
		}
		for _, child := range n.children {
			walk(child, inBody)
		}
	}
	walk(root, false)
	return out
}

func findXMLNodes(root *xmlNode, tag string) []*xmlNode {
	var out []*xmlNode
	var walk func(n *xmlNode)
	walk = func(n *xmlNode) {
		if n == nil {
			return
		}
		if n.tag == tag {
			out = append(out, n)
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	walk(root)
	return out
}

func preferredXMLText(node *xmlNode) string {
	if text := xmlAttr(node, "text"); text != "" {
		return text
	}
	return nodeRawText(node)
}

func nodeRawText(node *xmlNode) string {
	var b strings.Builder
	var write func(n *xmlNode)
	write = func(n *xmlNode) {
		if n == nil {
			return
		}
		for _, c := range n.content {
			if c.node != nil {
				write(c.node)
			} else {
				b.WriteString(c.text)
			}
		}
	}
	write(node)
	return b.String()
}

func xmlAttr(node *xmlNode, names ...string) string {
	if node == nil {
		return ""
	}
	for _, name := range names {
		if v, ok := node.attrs[name]; ok {
			return v
		}
		switch {
		case strings.HasPrefix(name, "itunes:"):
			if v, ok := node.attrs[appleLyricsNS+":"+strings.TrimPrefix(name, "itunes:")]; ok {
				return v
			}
		case strings.HasPrefix(name, "ttm:"):
			if v, ok := node.attrs[ttmlMetaNS+":"+strings.TrimPrefix(name, "ttm:")]; ok {
				return v
			}
		case strings.HasPrefix(name, "xml:"):
			if v, ok := node.attrs[xmlNS+":"+strings.TrimPrefix(name, "xml:")]; ok {
				return v
			}
		}
	}
	return ""
}
