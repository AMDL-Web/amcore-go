package amhelper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	ammp4 "github.com/AMDL-Web/amcore-go/mp4"
	"github.com/AMDL-Web/amcore-go/widevine"
)

const (
	aacKept     = 64
	openedFor   = 30 * time.Second
	wvMaxActive = 64
	wvTTL       = 2 * time.Minute
)

type aacSong struct {
	media   string
	key     []byte
	seconds float64
}

type openedMedia struct {
	res    *http.Response
	cancel context.CancelFunc
	timer  *time.Timer
}

func (o *openedMedia) close() {
	if o.timer != nil {
		o.timer.Stop()
	}
	_ = o.res.Body.Close()
	o.cancel()
}

type mediaStatusError struct{ code int }

func (e *mediaStatusError) Error() string { return fmt.Sprintf("media: HTTP %d", e.code) }

func (s *server) openMedia(ctx context.Context, mediaURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := s.cdn.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, &mediaStatusError{res.StatusCode}
	}
	return res, nil
}

func (s *server) expireOpened(id string, opened *openedMedia) {
	s.mu.Lock()
	unclaimed := s.aacOpened[id] == opened
	if unclaimed {
		delete(s.aacOpened, id)
	}
	s.mu.Unlock()
	if unclaimed {
		opened.close()
	}
}

func (s *server) aacRegister(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Media   string  `json:"media"`
		Key     string  `json:"key"`
		Seconds float64 `json:"seconds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	key, err := hex.DecodeString(body.Key)
	switch {
	case !catalogID(id):
		err = errors.New("not a catalog ID")
	case !appleURL(body.Media):
		err = errors.New("not one of Apple's files")
	case err != nil || len(key) != 16:
		err = errors.New("not a 128-bit key in hex")
	case body.Seconds < 0 || body.Seconds > 24*3600:
		err = errors.New("not a song's length")
	}
	if err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	ctx, cancel := context.WithCancel(s.base())
	res, err := s.openMedia(ctx, body.Media)
	if err != nil {
		cancel()
		var status *mediaStatusError
		if errors.As(err, &status) {
			reply(w, http.StatusBadGateway, errorBody{"media", err.Error()})
		} else {
			fail(w, err)
		}
		return
	}
	head, err := ammp4.ReadHeader(res.Body)
	if err != nil {
		_ = res.Body.Close()
		cancel()
		fail(w, fmt.Errorf("media header: %w", err))
		return
	}
	loudness, _ := ammp4.ReadLoudness(head)
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), res.Body), res.Body}

	opened := &openedMedia{res: res, cancel: cancel}
	s.mu.Lock()
	s.aac.put(id, aacSong{media: body.Media, key: key, seconds: body.Seconds})
	if old := s.aacOpened[id]; old != nil {
		old.close()
	}
	s.aacOpened[id] = opened
	opened.timer = time.AfterFunc(openedFor, func() { s.expireOpened(id, opened) })
	s.mu.Unlock()

	reply(w, http.StatusOK, struct {
		OK       bool     `json:"ok"`
		Loudness Loudness `json:"loudness"`
	}{true, loudness})
}

func (s *server) aacSongFile(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, ok := strings.CutSuffix(r.PathValue("file"), ".m4a")
	if !ok || !catalogID(id) {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not a song"})
		return
	}
	s.mu.Lock()
	song, ok := s.aac.get(id)
	opened := s.aacOpened[id]
	delete(s.aacOpened, id)
	s.mu.Unlock()
	if !ok {
		reply(w, http.StatusNotFound, errorBody{"unknown", "the caller didn't hand this song over"})
		return
	}
	dec, err := ammp4.NewCENCDecrypter(song.key)
	if err != nil {
		fail(w, err)
		return
	}
	ctx := r.Context()
	var res *http.Response
	if opened != nil {
		if opened.timer != nil {
			opened.timer.Stop()
		}
		defer opened.cancel()
		stop := context.AfterFunc(ctx, opened.cancel)
		defer stop()
		res = opened.res
	} else if res, err = s.openMedia(ctx, song.media); err != nil {
		fail(w, err)
		return
	}
	body := newResumingBody(ctx, s.cdn, song.media, id, res)
	defer body.Close()

	w.Header().Set("Content-Type", "audio/mp4")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	headers := time.Since(start)
	var firstAudio time.Duration
	var prime uint64
	if song.seconds > 0 {
		prime = ammp4.AACPrimingSamples
	}
	err = ammp4.DecryptStream(
		ctx,
		bufio.NewReaderSize(body, 1<<20),
		w,
		func(int, bool) (ammp4.SampleDecrypter, error) { return dec, nil },
		ammp4.StreamOptions{
			Mode:            ammp4.OutputRefragment,
			DurationSeconds: song.seconds,
			PrimingSamples:  prime,
			OnFlush: func() {
				if flusher != nil {
					flusher.Flush()
				}
				if firstAudio == 0 && time.Since(start) > headers {
					firstAudio = time.Since(start)
				}
			},
		},
	)
	if err != nil && ctx.Err() == nil {
		log.Printf("amhelper: aac %s: %v", id, err)
		panic(http.ErrAbortHandler)
	}
	if err == nil {
		log.Printf("amhelper: aac %s: headers %dms, first audio %dms, total %dms",
			id, headers.Milliseconds(), firstAudio.Milliseconds(), time.Since(start).Milliseconds())
	}
}

type wvEntry struct {
	session *widevine.Session
	created time.Time
}

// widevineChallenge creates a pure-Go Widevine L3 license challenge using
// amcore-go/widevine, allowing out-of-process callers (e.g. TS plugins) to
// drop custom BigInt Widevine implementations.
func (s *server) widevineChallenge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		KID  string `json:"kid"`  // base64 or hex 16-byte KID
		PSSH string `json:"pssh"` // base64 PSSH box or init data
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	var sess *widevine.Session
	var err error
	switch {
	case body.PSSH != "":
		raw, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(body.PSSH))
		if derr != nil {
			reply(w, http.StatusBadRequest, errorBody{"badRequest", "invalid pssh base64"})
			return
		}
		sess, err = widevine.NewSessionFromPSSH(raw)
	case body.KID != "":
		kid, derr := decodeKID(body.KID)
		if derr != nil {
			reply(w, http.StatusBadRequest, errorBody{"badRequest", derr.Error()})
			return
		}
		sess, err = widevine.NewSession(kid)
	default:
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "kid or pssh is required"})
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		fail(w, err)
		return
	}
	sid := hex.EncodeToString(idBytes[:])
	now := time.Now()
	s.mu.Lock()
	for k, v := range s.wvSessions.all() {
		if now.Sub(v.created) > wvTTL {
			s.wvSessions.remove(k)
		}
	}
	s.wvSessions.put(sid, wvEntry{session: sess, created: now})
	s.mu.Unlock()

	reply(w, http.StatusOK, map[string]string{
		"session":   sid,
		"challenge": base64.StdEncoding.EncodeToString(sess.Challenge),
	})
}

// widevineKeys parses and HMAC-verifies a Widevine L3 license response for a
// pending session created by POST /widevine/challenge.
func (s *server) widevineKeys(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
		License string `json:"license"` // base64 license response
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	lic, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body.License))
	if err != nil || len(lic) == 0 {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "invalid license base64"})
		return
	}
	s.mu.Lock()
	ent, ok := s.wvSessions.get(body.Session)
	s.wvSessions.remove(body.Session)
	s.mu.Unlock()
	if !ok || time.Since(ent.created) > wvTTL {
		reply(w, http.StatusNotFound, errorBody{"unknown", "widevine session not found or expired"})
		return
	}
	keys, err := ent.session.Keys(lic)
	if err != nil {
		fail(w, err)
		return
	}
	type keyJSON struct {
		KID  string `json:"kid"`
		Key  string `json:"key"`
		Type int    `json:"type"`
	}
	out := make([]keyJSON, 0, len(keys))
	for _, k := range keys {
		out = append(out, keyJSON{
			KID:  hex.EncodeToString(k.KID),
			Key:  hex.EncodeToString(k.Key),
			Type: k.Type,
		})
	}
	reply(w, http.StatusOK, map[string]any{"keys": out})
}

func decodeKID(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if len(s) == 32 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == 16 {
			return b, nil
		}
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != 16 {
		return nil, errors.New("kid must be 16 bytes (hex or base64)")
	}
	return b, nil
}
