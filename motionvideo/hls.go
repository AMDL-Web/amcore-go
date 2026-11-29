package motionvideo

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/AMDL-Web/amcore-go/hls"
)

// DefaultMaxFileBytes is the default safety cap (25 MiB) for animated-cover MP4
// downloads when callers pass maxBytes <= 0 to Download* helpers.
const DefaultMaxFileBytes int64 = 25 << 20

const defaultMaxPlaylistBytes int64 = 1 << 20

// FetchFunc fetches raw bytes for a URL (used by callback-based HLS helpers).
type FetchFunc func(url string) ([]byte, error)

// ChooseByBounds fetches and parses an animated-cover HLS master playlist and
// selects the best H.264 variant matching targetW x targetH within maxW x maxH
// bounds via hls.PickVideoByBounds.
func ChooseByBounds(masterURL string, targetW, targetH, maxW, maxH int, get FetchFunc) (hls.VideoVariant, error) {
	text, err := get(masterURL)
	if err != nil {
		return hls.VideoVariant{}, err
	}
	vs, err := hls.ParseVideoMaster(string(text), masterURL)
	if err != nil {
		return hls.VideoVariant{}, err
	}
	v, ok := hls.PickVideoByBounds(vs, targetW, targetH, maxW, maxH)
	if !ok {
		return hls.VideoVariant{}, ErrNoVariant
	}
	return v, nil
}

// ChooseByShortSide fetches and parses an animated-cover HLS master playlist
// and selects the best variant whose shorter side meets minShortPx via
// hls.PickVideoByShortSide.
func ChooseByShortSide(masterURL string, minShortPx int, get FetchFunc) (hls.VideoVariant, error) {
	text, err := get(masterURL)
	if err != nil {
		return hls.VideoVariant{}, err
	}
	vs, err := hls.ParseVideoMaster(string(text), masterURL)
	if err != nil {
		return hls.VideoVariant{}, err
	}
	v, ok := hls.PickVideoByShortSide(vs, minShortPx)
	if !ok {
		return hls.VideoVariant{}, ErrNoVariant
	}
	return v, nil
}

// FetchVariant downloads a chosen video variant as one concatenated fragmented
// MP4 in memory by fetching each unique media file referenced in its media
// playlist via get.
func FetchVariant(v hls.VideoVariant, get FetchFunc) ([]byte, error) {
	media, err := get(v.URI)
	if err != nil {
		return nil, err
	}
	pl, err := hls.ParseVideoMedia(string(media), v.URI)
	if err != nil {
		return nil, err
	}
	var out []byte
	for _, f := range pl.Files {
		b, err := get(f)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// FetchByBounds selects an H.264 variant via ChooseByBounds and downloads its
// fragmented MP4 into memory via FetchVariant.
func FetchByBounds(masterURL string, targetW, targetH, maxW, maxH int, get FetchFunc) ([]byte, error) {
	v, err := ChooseByBounds(masterURL, targetW, targetH, maxW, maxH, get)
	if err != nil {
		return nil, err
	}
	return FetchVariant(v, get)
}

// FetchByShortSide selects a variant via ChooseByShortSide and downloads its
// fragmented MP4 into memory via FetchVariant.
func FetchByShortSide(masterURL string, minShortPx int, get FetchFunc) ([]byte, error) {
	v, err := ChooseByShortSide(masterURL, minShortPx, get)
	if err != nil {
		return nil, err
	}
	return FetchVariant(v, get)
}

// DownloadByBounds selects an H.264 variant within bounds over HTTP and streams
// its merged byte-range pieces into w, enforcing maxBytes (defaults to
// DefaultMaxFileBytes when <= 0).
func DownloadByBounds(ctx context.Context, client *http.Client, masterURL string, targetW, targetH, maxW, maxH int, w io.Writer, maxBytes int64) (hls.VideoVariant, int64, error) {
	c := httpClient(client)
	body, err := httpGetText(ctx, c, masterURL)
	if err != nil {
		return hls.VideoVariant{}, 0, err
	}
	vs, err := hls.ParseVideoMaster(body, masterURL)
	if err != nil {
		return hls.VideoVariant{}, 0, err
	}
	v, ok := hls.PickVideoByBounds(vs, targetW, targetH, maxW, maxH)
	if !ok {
		return hls.VideoVariant{}, 0, ErrNoVariant
	}
	n, err := DownloadVariant(ctx, c, v, w, maxBytes)
	return v, n, err
}

// DownloadByShortSide selects a variant matching minShortPx over HTTP and
// streams its merged byte-range pieces into w, enforcing maxBytes (defaults to
// DefaultMaxFileBytes when <= 0).
func DownloadByShortSide(ctx context.Context, client *http.Client, masterURL string, minShortPx int, w io.Writer, maxBytes int64) (hls.VideoVariant, int64, error) {
	c := httpClient(client)
	body, err := httpGetText(ctx, c, masterURL)
	if err != nil {
		return hls.VideoVariant{}, 0, err
	}
	vs, err := hls.ParseVideoMaster(body, masterURL)
	if err != nil {
		return hls.VideoVariant{}, 0, err
	}
	v, ok := hls.PickVideoByShortSide(vs, minShortPx)
	if !ok {
		return hls.VideoVariant{}, 0, ErrNoVariant
	}
	n, err := DownloadVariant(ctx, c, v, w, maxBytes)
	return v, n, err
}

// DownloadVariant fetches the media playlist for variant and streams each
// merged byte-range piece (hls.VideoMediaPlaylist.Pieces) into w using HTTP
// Range requests when applicable. If the server replies 200 OK instead of
// 206 Partial Content for a ranged piece, the prefix before piece.Offset is
// discarded and exactly piece.Length bytes are copied.
func DownloadVariant(ctx context.Context, client *http.Client, variant hls.VideoVariant, w io.Writer, maxBytes int64) (int64, error) {
	c := httpClient(client)
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFileBytes
	}
	body, err := httpGetText(ctx, c, variant.URI)
	if err != nil {
		return 0, err
	}
	pl, err := hls.ParseVideoMedia(body, variant.URI)
	if err != nil {
		return 0, err
	}
	var written int64
	for _, piece := range pl.Pieces {
		n, err := copyPiece(ctx, c, w, piece, maxBytes-written)
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func httpClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return http.DefaultClient
}

func httpGetText(ctx context.Context, c *http.Client, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("motionvideo: GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, defaultMaxPlaylistBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > defaultMaxPlaylistBytes {
		return "", fmt.Errorf("motionvideo: playlist %s exceeds %d bytes", rawURL, defaultMaxPlaylistBytes)
	}
	return string(b), nil
}

func copyPiece(ctx context.Context, c *http.Client, w io.Writer, piece hls.VideoPiece, budget int64) (int64, error) {
	if budget <= 0 {
		return 0, ErrFileTooLarge
	}
	if piece.Length > 0 && piece.Length > budget {
		return 0, ErrFileTooLarge
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, piece.URI, nil)
	if err != nil {
		return 0, err
	}
	if piece.Length > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", piece.Offset, piece.Offset+piece.Length-1))
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("motionvideo: GET %s: HTTP %d", piece.URI, resp.StatusCode)
	}

	var src io.Reader = resp.Body
	if piece.Length > 0 && resp.StatusCode == http.StatusOK {
		if piece.Offset > 0 {
			if _, err := io.CopyN(io.Discard, resp.Body, piece.Offset); err != nil {
				return 0, err
			}
		}
		src = io.LimitReader(resp.Body, piece.Length)
	}

	n, err := io.Copy(w, io.LimitReader(src, budget+1))
	if err != nil {
		return n, err
	}
	if n > budget {
		return n, ErrFileTooLarge
	}
	if piece.Length > 0 && n < piece.Length {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}
