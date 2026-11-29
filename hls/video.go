package hls

import (
	"bufio"
	"slices"
	"strconv"
	"strings"
)

// VideoVariant is one video rendition declared in an animated-cover HLS master playlist.
type VideoVariant struct {
	URI       string
	Width     int
	Height    int
	Codecs    string
	Bandwidth int     // AVERAGE-BANDWIDTH if present, otherwise BANDWIDTH
	FrameRate float64 // FRAME-RATE, 0 when not specified
}

// VideoPiece is a contiguous byte range of a video media file.
// Length < 0 indicates the entire file should be fetched.
type VideoPiece struct {
	URI    string
	Offset int64
	Length int64
}

// VideoMediaPlaylist holds the parsed initialization section and segments of an
// unencrypted animated-cover video media playlist.
type VideoMediaPlaylist struct {
	// Pieces contains ordered byte-range spans with contiguous ranges in the same
	// file merged together (Apple's animated covers typically collapse to one piece).
	Pieces []VideoPiece
	// Files contains unique resolved media file URLs in appearance order, for callers
	// that fetch each underlying MP4 file whole.
	Files []string
}

// ParseVideoMaster parses the video renditions of an HLS master playlist,
// resolving their URIs against baseURL. I-frame (trick play) renditions are ignored.
func ParseVideoMaster(body, baseURL string) ([]VideoVariant, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var out []VideoVariant
	var pending *VideoVariant

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			w, h := parseResolution(attrs["RESOLUTION"])
			bw := atoi(firstNonEmpty(attrs["AVERAGE-BANDWIDTH"], attrs["BANDWIDTH"]))
			fps, _ := strconv.ParseFloat(attrs["FRAME-RATE"], 64)
			pending = &VideoVariant{
				Width:     w,
				Height:    h,
				Codecs:    attrs["CODECS"],
				Bandwidth: bw,
				FrameRate: fps,
			}
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		case pending != nil:
			pending.URI = ResolveURL(baseURL, line)
			out = append(out, *pending)
			pending = nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrNoVariants
	}
	return out, nil
}

// PickVideoByShortSide chooses the video rendition to display at least minShortPx
// pixels on its shorter side: prefers H.264 ("avc1") renditions when present,
// picking the smallest rendition whose shorter side >= minShortPx (highest
// bandwidth on tie), or the largest available rendition when none reaches minShortPx.
func PickVideoByShortSide(variants []VideoVariant, minShortPx int) (VideoVariant, bool) {
	candidates := variants
	var avc []VideoVariant
	for _, v := range variants {
		if strings.HasPrefix(v.Codecs, "avc1") {
			avc = append(avc, v)
		}
	}
	if len(avc) > 0 {
		candidates = avc
	}
	short := func(v VideoVariant) int { return min(v.Width, v.Height) }

	var best VideoVariant
	found := false
	for _, v := range candidates {
		if short(v) < minShortPx {
			continue
		}
		if !found || short(v) < short(best) || (short(v) == short(best) && v.Bandwidth > best.Bandwidth) {
			best, found = v, true
		}
	}
	if found {
		return best, true
	}
	for _, v := range candidates {
		if !found || short(v) > short(best) || (short(v) == short(best) && v.Bandwidth > best.Bandwidth) {
			best, found = v, true
		}
	}
	return best, found
}

// PickVideoByBounds chooses an H.264 ("avc1") rendition to display at targetW x targetH
// pixels within maxW x maxH bounds: prefers the smallest pixel area covering
// targetW x targetH (lowest bandwidth on tie), otherwise the largest rendition
// within bounds.
func PickVideoByBounds(variants []VideoVariant, targetW, targetH, maxW, maxH int) (VideoVariant, bool) {
	var fits, under []VideoVariant
	for _, v := range variants {
		if !strings.HasPrefix(v.Codecs, "avc1") || v.Width <= 0 || v.Height <= 0 {
			continue
		}
		if (maxW > 0 && v.Width > maxW) || (maxH > 0 && v.Height > maxH) {
			continue
		}
		if v.Width >= targetW && v.Height >= targetH {
			fits = append(fits, v)
		} else {
			under = append(under, v)
		}
	}
	better := func(a, b VideoVariant, smaller bool) bool {
		if pa, pb := a.Width*a.Height, b.Width*b.Height; pa != pb {
			return (pa < pb) == smaller
		}
		return a.Bandwidth < b.Bandwidth
	}
	pick := func(list []VideoVariant, smaller bool) (VideoVariant, bool) {
		if len(list) == 0 {
			return VideoVariant{}, false
		}
		best := list[0]
		for _, v := range list[1:] {
			if better(v, best, smaller) {
				best = v
			}
		}
		return best, true
	}
	if v, ok := pick(fits, true); ok {
		return v, true
	}
	return pick(under, false)
}

// ParseVideoMedia reads the initialization section and segments of an unencrypted
// video media playlist, resolving URIs against baseURL, merging contiguous byte
// ranges in the same file into Pieces, and recording unique file URLs in Files.
// Encrypted playlists (any #EXT-X-KEY with METHOD != NONE) return ErrEncryptedStream.
func ParseVideoMedia(body, baseURL string) (VideoMediaPlaylist, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)

	var out VideoMediaPlaylist
	add := func(ref, rawRange string) error {
		uri := ResolveURL(baseURL, ref)
		if !slices.Contains(out.Files, uri) {
			out.Files = append(out.Files, uri)
		}
		p := VideoPiece{URI: uri, Length: -1}
		if rawRange != "" {
			br, err := ParseByteRange(rawRange)
			if err != nil {
				return err
			}
			p.Length = br.Length
			if br.HasOffset {
				p.Offset = br.Offset
			} else if len(out.Pieces) > 0 && out.Pieces[len(out.Pieces)-1].URI == uri && out.Pieces[len(out.Pieces)-1].Length >= 0 {
				last := out.Pieces[len(out.Pieces)-1]
				p.Offset = last.Offset + last.Length
			}
		}
		if len(out.Pieces) > 0 {
			last := &out.Pieces[len(out.Pieces)-1]
			if last.URI == p.URI && last.Length >= 0 && p.Length >= 0 && last.Offset+last.Length == p.Offset {
				last.Length += p.Length
				return nil
			}
		}
		out.Pieces = append(out.Pieces, p)
		return nil
	}

	pendingRange := ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if !strings.EqualFold(attrs["METHOD"], "NONE") {
				return VideoMediaPlaylist{}, ErrEncryptedStream
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if u := attrs["URI"]; u != "" {
				if err := add(u, attrs["BYTERANGE"]); err != nil {
					return VideoMediaPlaylist{}, err
				}
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			pendingRange = strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		default:
			if err := add(line, pendingRange); err != nil {
				return VideoMediaPlaylist{}, err
			}
			pendingRange = ""
		}
	}
	if err := sc.Err(); err != nil {
		return VideoMediaPlaylist{}, err
	}
	if len(out.Pieces) == 0 {
		return VideoMediaPlaylist{}, ErrNoSegments
	}
	return out, nil
}

func parseResolution(s string) (w, h int) {
	ws, hs, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "x")
	if !ok {
		return 0, 0
	}
	w, _ = strconv.Atoi(ws)
	h, _ = strconv.Atoi(hs)
	return w, h
}
