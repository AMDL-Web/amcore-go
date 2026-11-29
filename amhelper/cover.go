package amhelper

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // Apple blobstore covers are often JPEG labelled PNG or vice versa
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	coverWidth = 600
	coverTime  = 3 * time.Minute
	coverMost  = 40 << 20
)

var coverNamePattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f-]{27}$`)

type covers struct {
	dir  string
	http *http.Client
}

func newCovers(dir string, transport http.RoundTripper) *covers {
	c := &http.Client{Timeout: coverTime}
	if transport != nil {
		c.Transport = transport
	}
	return &covers{dir: dir, http: c}
}

func (s *server) cover(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	switch {
	case s.covers.dir == "":
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "no folder for covers"})
		return
	case !coverNamePattern.MatchString(name):
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not a cover's name"})
		return
	case !blobstoreURL(body.URL):
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not one of Apple's blobstore links"})
		return
	}
	// Detached from the caller's request context, but bound to server shutdown.
	ctx, cancel := context.WithTimeout(s.base(), coverTime)
	defer cancel()
	if err := s.covers.keep(ctx, name, body.URL); err != nil {
		reply(w, http.StatusBadGateway, errorBody{"failed", err.Error()})
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func blobstoreURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && strings.HasSuffix(u.Hostname(), ".blobstore.apple.com")
}

func (c *covers) keep(ctx context.Context, name, link string) error {
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("cover: HTTP %d", res.StatusCode)
	}
	img, _, err := image.Decode(io.LimitReader(res.Body, coverMost))
	if err != nil {
		return fmt.Errorf("cover: %w", err)
	}
	if img.Bounds().Dx() > coverWidth {
		img = shrinkImage(img, coverWidth)
	}
	f, err := os.CreateTemp(c.dir, ".cover-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 88}); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o644)
	return os.Rename(tmpName, filepath.Join(c.dir, "cover-"+name+".jpg"))
}

// shrinkImage performs separable area-averaged downscaling to width pixels.
func shrinkImage(img image.Image, width int) image.Image {
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	height := max(1, (sh*width+sw/2)/sw)
	across := make([]float64, width*sh*3)
	xw := pixelSpans(sw, width)
	for y := range sh {
		for x, span := range xw {
			var r, g, bl float64
			for _, p := range span {
				cr, cg, cb, _ := img.At(b.Min.X+p.at, b.Min.Y+y).RGBA()
				r += float64(cr) * p.w
				g += float64(cg) * p.w
				bl += float64(cb) * p.w
			}
			i := (y*width + x) * 3
			across[i], across[i+1], across[i+2] = r, g, bl
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	yw := pixelSpans(sh, height)
	for y, span := range yw {
		for x := range width {
			var r, g, bl float64
			for _, p := range span {
				i := (p.at*width + x) * 3
				r += across[i] * p.w
				g += across[i+1] * p.w
				bl += across[i+2] * p.w
			}
			o := out.PixOffset(x, y)
			out.Pix[o], out.Pix[o+1], out.Pix[o+2], out.Pix[o+3] = clamp8(r), clamp8(g), clamp8(bl), 0xff
		}
	}
	return out
}

type pixelWeight struct {
	at int
	w  float64
}

func pixelSpans(from, n int) [][]pixelWeight {
	scale := float64(from) / float64(n)
	out := make([][]pixelWeight, n)
	for i := range n {
		lo, hi := float64(i)*scale, float64(i+1)*scale
		for p := int(lo); p < from && float64(p) < hi; p++ {
			w := min(hi, float64(p+1)) - max(lo, float64(p))
			if w > 0 {
				out[i] = append(out[i], pixelWeight{p, w / scale})
			}
		}
	}
	return out
}

func clamp8(v float64) uint8 {
	v = v/257 + 0.5
	if v > 255 {
		return 255
	}
	return uint8(v)
}
