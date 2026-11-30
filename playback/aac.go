package playback

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AMDL-Web/amcore-go/amhelper"
	"github.com/AMDL-Web/amcore-go/ampapi"
	"github.com/AMDL-Web/amcore-go/hls"
	"github.com/AMDL-Web/amcore-go/widevine"
)

const aacBitRate = 256000

type aacResolved struct {
	media   string
	key     string
	seconds float64
}

func (r *Resolver) userToken(ctx context.Context, refresh bool) (string, error) {
	tok, err := r.mediaUserToken(ctx, refresh)
	if err != nil {
		return "", wrapError("media user token", err)
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", errorf("media user token", "signIn", nil, "sign in first")
	}
	return tok, nil
}

// withUserRetry runs call with the current media-user-token, replacing it once
// when Apple says the token itself was refused.
func (r *Resolver) withUserRetry(ctx context.Context, call func(string) error) error {
	tok, err := r.userToken(ctx, false)
	if err != nil {
		return err
	}
	err = call(tok)
	if !tokenRefused(err) {
		return err
	}
	fresh, ferr := r.userToken(ctx, true)
	if ferr != nil || fresh == "" || fresh == tok {
		return err
	}
	return call(fresh)
}

func tokenRefused(err error) bool {
	var pe ampapi.PlaybackError
	if errors.As(err, &pe) && pe.UserTokenRejected() {
		return true
	}
	var re ampapi.RequestError
	return errors.As(err, &re) && (re.StatusCode == http.StatusUnauthorized || re.StatusCode == http.StatusForbidden)
}

func (r *Resolver) resolveAAC(ctx context.Context, id string) (*aacResolved, error) {
	if ent, ok := r.cachedAAC(id); ok && ent.Seconds > 0 {
		return &aacResolved{media: ent.Media, key: ent.Key, seconds: ent.Seconds}, nil
	}

	var playlist string
	err := r.withUserRetry(ctx, func(tok string) error {
		var err error
		playlist, err = r.api.WebPlayback(ctx, tok, id)
		return err
	})
	if err != nil {
		return nil, wrapError("webPlayback", err)
	}
	media, err := r.fetchAACPlaylist(ctx, playlist)
	if err != nil {
		return nil, err
	}

	cached, _ := r.cachedAAC(id)
	key := cached.Key
	if cached.Media != media.MediaURI || key == "" {
		key, err = r.contentKey(ctx, id, media)
		if err != nil {
			return nil, err
		}
	}
	ent := aacEntry{Media: media.MediaURI, Key: key, Seconds: media.Duration}
	r.rememberAAC(id, ent)
	return &aacResolved{media: ent.Media, key: ent.Key, seconds: ent.Seconds}, nil
}

func (r *Resolver) fetchAACPlaylist(ctx context.Context, playlistURL string) (*hls.AACLCMedia, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, playlistURL, nil)
	if err != nil {
		return nil, wrapError("aac playlist", err)
	}
	res, err := r.http.Do(req)
	if err != nil {
		return nil, wrapError("aac playlist", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errorf("aac playlist", "unavailable", nil, "Apple Music playlist answered HTTP %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, wrapError("aac playlist", err)
	}
	media, err := hls.ParseAACLCMedia(string(raw), playlistURL)
	if err != nil {
		return nil, errorf("aac playlist", "unavailable", err, "")
	}
	return &media, nil
}

func decodeKID(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("invalid base64 key id")
}

// widevineKeyID is a KID in the form it is cached by: the lowercase hex of
// its last sixteen bytes, which is the content key id Apple's playlists use.
func widevineKeyID(raw string) string {
	kid, err := decodeKID(raw)
	if err != nil || len(kid) == 0 {
		return ""
	}
	if len(kid) > 16 {
		kid = kid[len(kid)-16:]
	}
	return hex.EncodeToString(kid)
}

func (r *Resolver) contentKey(ctx context.Context, id string, media *hls.AACLCMedia) (string, error) {
	kid, err := decodeKID(media.KID)
	if err != nil {
		return "", errorf("widevine", "unavailable", err, "")
	}
	kidKey := widevineKeyID(media.KID)
	if key, ok := r.cachedWidevine(kidKey); ok {
		return key, nil
	}
	session, err := widevine.NewSession(kid)
	if err != nil {
		return "", wrapError("widevine", err)
	}
	challenge := base64.StdEncoding.EncodeToString(session.Challenge)
	var licenseB64 string
	err = r.withUserRetry(ctx, func(tok string) error {
		var err error
		licenseB64, err = r.api.License(ctx, tok, id, challenge, media.KeyURI)
		return err
	})
	if err != nil {
		return "", wrapError("widevine license", err)
	}
	license, err := base64.StdEncoding.DecodeString(licenseB64)
	if err != nil {
		return "", errorf("widevine license", "unavailable", err, "")
	}
	keys, err := session.Keys(license)
	if err != nil {
		return "", wrapError("widevine license", err)
	}
	var content []widevine.Key
	for _, k := range keys {
		if k.Type == widevine.KeyTypeContent && len(k.Key) != 0 {
			content = append(content, k)
		}
	}
	for _, k := range content {
		if len(kid) >= 16 && bytes.Equal(k.KID, kid[len(kid)-16:]) {
			key := hex.EncodeToString(k.Key)
			r.rememberWidevine(kidKey, key)
			return key, nil
		}
	}
	if len(content) == 0 {
		return "", errorf("widevine license", "unavailable", nil, "Apple Music sent no content key")
	}
	key := hex.EncodeToString(content[0].Key)
	r.rememberWidevine(kidKey, key)
	return key, nil
}

func (r *Resolver) materializeAAC(ctx context.Context, plan *streamPlan) (*Stream, error) {
	base, err := r.helperBaseURL(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Loudness *amhelper.Loudness `json:"loudness"`
	}
	err = r.helperJSON(ctx, http.MethodPost, base+"/aac/"+plan.id, map[string]any{
		"media":   plan.aac.media,
		"key":     plan.aac.key,
		"seconds": plan.aac.seconds,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &Stream{
		URL:      base + "/aac/" + plan.id + ".m4a",
		Type:     "m4a",
		Duration: durationSeconds(plan.aac.seconds),
		Codec:    "aac",
		BitRate:  aacBitRate,
		Quality:  "high",
		Loudness: out.Loudness,
	}, nil
}

func durationSeconds(seconds float64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

func (r *Resolver) resolveUpload(ctx context.Context, id string) (string, error) {
	var link string
	err := r.withUserRetry(ctx, func(tok string) error {
		var err error
		link, err = r.api.UploadAsset(ctx, tok, id)
		return err
	})
	if err != nil {
		return "", wrapError("upload webPlayback", err)
	}
	return link, nil
}

func (r *Resolver) materializeUpload(ctx context.Context, plan *streamPlan) (*Stream, error) {
	base, err := r.helperBaseURL(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Size int64 `json:"size"`
	}
	err = r.helperJSON(ctx, http.MethodPost, base+"/upload/"+plan.id, map[string]string{"url": plan.uploadURL}, &out)
	if err != nil {
		return nil, err
	}
	return &Stream{
		URL:     base + "/upload/" + plan.id + ".m4a",
		Type:    "m4a",
		Codec:   "aac",
		BitRate: aacBitRate,
		Quality: "high",
		Size:    out.Size,
	}, nil
}

var errAACPlaylist = errors.New("aac playlist")

func (e aacResolved) String() string {
	return fmt.Sprintf("aac %.3fs", e.seconds)
}
