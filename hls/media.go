package hls

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// MediaPlaylist holds the parsed metadata of a FairPlay enhanced-HLS media playlist.
type MediaPlaylist struct {
	// MediaURI is the resolved #EXT-X-MAP URI (typically the fragmented MP4 file).
	MediaURI string
	// MapRange is the parsed #EXT-X-MAP BYTERANGE attribute, or nil when absent.
	MapRange *ByteRange
	// HeadLen is the length in bytes of the initialization segment (ftyp+moov)
	// when #EXT-X-MAP declares a BYTERANGE starting at offset 0 (or no offset); 0 otherwise.
	HeadLen int
	// Keys starts with PrefetchKey followed by unique FairPlay skd:// key URIs in
	// playlist appearance order. Non-FairPlay keys (Widevine, PlayReady) are ignored.
	Keys []string
	// Duration is the sum of positive #EXTINF segment durations in seconds.
	Duration float64
	// Segments lists every media segment in playlist order with its resolved URI,
	// active FairPlay KeyURI, optional ByteRange, and Duration.
	Segments []Segment
}

// AACLCMedia holds the parsed metadata of a Widevine-encrypted AAC-LC WebPlayback playlist.
type AACLCMedia struct {
	// MediaURI is the resolved #EXT-X-MAP URI.
	MediaURI string
	// MapRange is the parsed #EXT-X-MAP BYTERANGE attribute, or nil when absent.
	MapRange *ByteRange
	// HeadLen is the length in bytes of the initialization segment when offset is 0 or absent.
	HeadLen int
	// KeyURI is the full Widevine #EXT-X-KEY URI (e.g. "data:text/plain;base64,...").
	KeyURI string
	// KID is the base64-encoded key identifier extracted after the comma in KeyURI.
	KID string
	// Duration is the sum of positive #EXTINF segment durations in seconds.
	Duration float64
	// Segments lists every media segment in playlist order.
	Segments []Segment
}

// isFairPlayKey reports whether an #EXT-X-KEY attribute map declares an Apple
// FairPlay key (KEYFORMAT="com.apple.streamingkeydelivery", or empty KEYFORMAT
// with an skd:// URI) using SAMPLE-AES (or unspecified METHOD).
// Widevine and PlayReady key declarations return false so they never replace or
// pollute the active FairPlay key context.
func isFairPlayKey(attrs map[string]string) bool {
	uri := attrs["URI"]
	if !strings.HasPrefix(uri, "skd://") {
		return false
	}
	format := attrs["KEYFORMAT"]
	if format != "" && !strings.EqualFold(format, FairPlayKeyFormat) {
		return false
	}
	method := attrs["METHOD"]
	if method != "" && !strings.EqualFold(method, "SAMPLE-AES") {
		return false
	}
	return true
}

// ParseMediaPlaylist parses a FairPlay-encrypted HLS media playlist (ALAC, AAC,
// HE-AAC, binaural, downmix, E-AC-3, AC-3).
//
// Multi-DRM playlists declaring Widevine or PlayReady #EXT-X-KEY lines alongside
// FairPlay are handled cleanly: only FairPlay keys (KEYFORMAT="com.apple.streamingkeydelivery"
// or empty KEYFORMAT with skd:// URI and SAMPLE-AES method) update the active key
// context and are collected into Keys.
func ParseMediaPlaylist(body, baseURL string) (MediaPlaylist, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)

	out := MediaPlaylist{
		Keys: []string{PrefetchKey},
	}

	var currentKey string
	var pendingDur float64
	var pendingRange *ByteRange

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if strings.EqualFold(attrs["METHOD"], "NONE") {
				currentKey = ""
				continue
			}
			if isFairPlayKey(attrs) {
				uri := attrs["URI"]
				currentKey = uri
				if !slices.Contains(out.Keys, uri) {
					out.Keys = append(out.Keys, uri)
				}
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if u := attrs["URI"]; u != "" {
				out.MediaURI = ResolveURL(baseURL, u)
			}
			if raw := attrs["BYTERANGE"]; raw != "" {
				if br, err := ParseByteRange(raw); err == nil {
					out.MapRange = &br
					if !br.HasOffset || br.Offset == 0 {
						out.HeadLen = int(br.Length)
					}
				}
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			raw := strings.TrimPrefix(line, "#EXTINF:")
			raw, _, _ = strings.Cut(raw, ",")
			if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) {
				pendingDur = f
				out.Duration += f
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			raw := strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
			if br, err := ParseByteRange(raw); err == nil {
				pendingRange = &br
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			segURI := ResolveURL(baseURL, line)
			resolveImplicitByteRange(pendingRange, segURI, out.Segments, out.MediaURI, out.MapRange)
			out.Segments = append(out.Segments, Segment{
				URI:       segURI,
				KeyURI:    currentKey,
				ByteRange: pendingRange,
				Duration:  pendingDur,
			})
			pendingDur = 0
			pendingRange = nil
		}
	}
	if err := sc.Err(); err != nil {
		return MediaPlaylist{}, err
	}
	if out.MediaURI == "" {
		return MediaPlaylist{}, ErrNoMediaURI
	}
	return out, nil
}

// ParseAACLCMedia parses a Widevine-encrypted AAC-LC WebPlayback media playlist.
// When multiple #EXT-X-KEY declarations appear (multi-DRM), an explicit Widevine
// KEYFORMAT (urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed) takes precedence over
// untagged data: URIs, and FairPlay/PlayReady keys are ignored.
func ParseAACLCMedia(body, baseURL string) (AACLCMedia, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)

	var out AACLCMedia
	var hasExplicitWidevine bool
	var pendingDur float64
	var pendingRange *ByteRange

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			uri := attrs["URI"]
			if uri == "" {
				continue
			}
			format := strings.ToLower(attrs["KEYFORMAT"])
			isWV := strings.Contains(format, WidevineSystemID)
			isFallback := format == "" && !strings.HasPrefix(uri, "skd://") && strings.Contains(uri, ",")
			if isWV || (!hasExplicitWidevine && isFallback) {
				if _, kid, ok := strings.Cut(uri, ","); ok && kid != "" {
					out.KeyURI = uri
					out.KID = kid
					if isWV {
						hasExplicitWidevine = true
					}
				}
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if u := attrs["URI"]; u != "" {
				out.MediaURI = ResolveURL(baseURL, u)
			}
			if raw := attrs["BYTERANGE"]; raw != "" {
				if br, err := ParseByteRange(raw); err == nil {
					out.MapRange = &br
					if !br.HasOffset || br.Offset == 0 {
						out.HeadLen = int(br.Length)
					}
				}
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			raw := strings.TrimPrefix(line, "#EXTINF:")
			raw, _, _ = strings.Cut(raw, ",")
			if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) {
				pendingDur = f
				out.Duration += f
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			raw := strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
			if br, err := ParseByteRange(raw); err == nil {
				pendingRange = &br
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			segURI := ResolveURL(baseURL, line)
			resolveImplicitByteRange(pendingRange, segURI, out.Segments, out.MediaURI, out.MapRange)
			out.Segments = append(out.Segments, Segment{
				URI:       segURI,
				KeyURI:    out.KeyURI,
				ByteRange: pendingRange,
				Duration:  pendingDur,
			})
			pendingDur = 0
			pendingRange = nil
		}
	}
	if err := sc.Err(); err != nil {
		return AACLCMedia{}, err
	}
	if out.MediaURI == "" {
		return AACLCMedia{}, ErrNoMediaURI
	}
	if out.KeyURI == "" || out.KID == "" {
		return AACLCMedia{}, ErrNoWidevineKey
	}
	if _, err := decodeBase64Flexible(out.KID); err != nil {
		return AACLCMedia{}, fmt.Errorf("hls: decode aac-lc KID: %w", err)
	}
	return out, nil
}

// resolveImplicitByteRange resolves an #EXT-X-BYTERANGE tag with an omitted
// @offset per RFC 8216 §4.3.2.2: the sub-range begins at the byte immediately
// following the previous media segment's sub-range on the same resource (or
// after #EXT-X-MAP's byte range when it is the first segment on that resource).
func resolveImplicitByteRange(br *ByteRange, segURI string, segments []Segment, mapURI string, mapRange *ByteRange) {
	if br == nil || br.HasOffset {
		return
	}
	for i := len(segments) - 1; i >= 0; i-- {
		if segments[i].URI == segURI {
			if segments[i].ByteRange != nil {
				br.Offset = segments[i].ByteRange.Offset + segments[i].ByteRange.Length
			}
			return
		}
	}
	if mapRange != nil && mapURI == segURI {
		br.Offset = mapRange.Offset + mapRange.Length
	}
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
