package playback

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/AMDL-Web/amcore-go/amhelper"
	"github.com/AMDL-Web/amcore-go/hls"
)

const (
	losslessMaxRate = 48000
	hiResMaxRate    = 192000
	hiResMaxBits    = 24
)

type streamPlanKind int

const (
	planAAC streamPlanKind = iota
	planFairPlay
	planUpload
)

type streamPlan struct {
	id        string
	kind      streamPlanKind
	aac       *aacResolved
	fairplay  *fairplayPrepared
	uploadURL string

	quality    string
	codec      string
	atmos      bool
	bitRate    int
	sampleRate int
	bitDepth   int
	seconds    float64
	loudness   *amhelper.Loudness
	noAtmos    bool
}

type fairplayPrepared struct {
	prepareQuery url.Values
	songQuery    string
}

type qualityAsk struct {
	level  string
	atmos  string // "", "headphones", "speakers"
	direct bool   // the quality itself was atmos-headphones/speakers
}

func splitQuality(raw string) qualityAsk {
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "atmos-headphones":
		return qualityAsk{level: "high", atmos: "headphones", direct: true}
	case "atmos-speakers":
		return qualityAsk{level: "high", atmos: "speakers", direct: true}
	}
	level, atmos, _ := strings.Cut(raw, "+")
	if atmos != "headphones" && atmos != "speakers" {
		atmos = ""
	}
	switch level {
	case "efficient", "high", "lossless", "hires":
	default:
		level = "high"
	}
	return qualityAsk{level: level, atmos: atmos}
}

type candidate struct {
	quality    string
	hlsKind    string
	codec      string
	atmos      bool
	maxRate    int
	maxBits    int
	deviceHint bool
}

func candidatesFor(ask qualityAsk, audio audioInfo, known bool) []candidate {
	var out []candidate
	if ask.atmos != "" && (!known || audio.atmos) {
		q := candidate{atmos: true, codec: "aac"}
		if ask.atmos == "headphones" {
			q.quality = "atmos-binaural"
			q.hlsKind = "binaural"
			q.codec = "aac-binaural"
		} else {
			q.quality = "atmos-downmix"
			q.hlsKind = "downmix"
			q.codec = "aac-downmix"
		}
		out = append(out, q)
	}
	switch ask.level {
	case "hires", "lossless":
		if !known || audio.lossless {
			q := candidate{quality: ask.level, codec: "alac", maxBits: hiResMaxBits}
			if ask.level == "hires" {
				q.maxRate = hiResMaxRate
				q.deviceHint = known && audio.hiRes
			} else {
				q.maxRate = losslessMaxRate
			}
			out = append(out, q)
		}
	case "efficient":
		out = append(out, candidate{quality: "efficient", hlsKind: "he", codec: "he"})
	}
	return out
}

func (r *Resolver) audioOf(ctx context.Context, id, token string) (audioInfo, bool) {
	if a, ok := r.cachedAudio(id); ok {
		return a, true
	}
	sf := ""
	if r.storefront != nil {
		var err error
		sf, err = r.storefront(ctx)
		if err != nil {
			return audioInfo{}, false
		}
	}
	sf = strings.ToLower(strings.TrimSpace(sf))
	if sf == "" {
		var err error
		sf, err = r.api.AccountStorefront(ctx, token)
		if err != nil {
			return audioInfo{}, false
		}
	}
	song, err := r.api.SongMetadata(ctx, sf, id)
	if err != nil {
		// Catalog metadata is an optimization and a negative hint, never a reason
		// to keep a playable song from being tried.
		return audioInfo{}, false
	}
	a := audioInfo{master: song.EnhancedHLS}
	for _, trait := range song.AudioTraits {
		switch trait {
		case "lossless":
			a.lossless = true
		case "hi-res-lossless":
			a.hiRes = true
		case "atmos":
			a.atmos = true
		}
	}
	r.rememberAudio(id, a)
	return a, true
}

func (r *Resolver) wrapperAvailable(ctx context.Context) error {
	if r.wrapper == nil {
		return ErrNoWrapper
	}
	_, err := r.wrapper(ctx)
	return err
}

func (r *Resolver) prepareFairPlay(ctx context.Context, req Request, audio audioInfo, known bool, c candidate, ahead bool) (*streamPlan, error) {
	if r.noAudioKnown(req.ID, c.quality) {
		return nil, errCandidateMissing
	}
	if err := r.wrapperAvailable(ctx); err != nil {
		return nil, err
	}
	base, err := r.helperBaseURL(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if known && audio.master != "" {
		q.Set("master", audio.master)
		if c.deviceHint && c.quality == "hires" {
			q.Set("device", "1")
		}
	}
	if c.hlsKind != "" {
		q.Set("kind", c.hlsKind)
	}
	if c.maxRate > 0 {
		q.Set("maxRate", strconv.Itoa(c.maxRate))
	}
	if c.maxBits > 0 {
		q.Set("maxBits", strconv.Itoa(c.maxBits))
	}
	if ahead {
		q.Set("ahead", "1")
	}
	prepareURL := base + "/prepare/" + url.PathEscape(req.ID)
	if enc := q.Encode(); enc != "" {
		prepareURL += "?" + enc
	}
	var out struct {
		Codec      string             `json:"codec"`
		SampleRate int                `json:"sampleRate"`
		BitDepth   int                `json:"bitDepth"`
		Bandwidth  int                `json:"bandwidth"`
		BitRate    int                `json:"bitRate"`
		Seconds    float64            `json:"seconds"`
		Loudness   *amhelper.Loudness `json:"loudness"`
	}
	err = r.helperJSON(ctx, http.MethodGet, prepareURL, nil, &out)
	if err != nil {
		if helperErrorCode(err) == "noAudio" || helperErrorCode(err) == "noALAC" {
			r.rememberNoAudio(req.ID, c.quality)
			return nil, errCandidateMissing
		}
		return nil, err
	}
	songURL := base + "/song/" + url.PathEscape(req.ID) + ".m4a"
	if enc := q.Encode(); enc != "" {
		songURL += "?" + enc
	}
	bitRate := out.BitRate
	if bitRate == 0 {
		bitRate = out.Bandwidth
	}
	codec := c.codec
	if codec == "" {
		codec = out.Codec
	}
	return &streamPlan{
		id:         req.ID,
		kind:       planFairPlay,
		fairplay:   &fairplayPrepared{prepareQuery: q, songQuery: songURL},
		quality:    c.quality,
		codec:      codec,
		atmos:      c.atmos,
		bitRate:    bitRate,
		sampleRate: out.SampleRate,
		bitDepth:   out.BitDepth,
		seconds:    out.Seconds,
		loudness:   out.Loudness,
	}, nil
}

var errCandidateMissing = errors.New("candidate missing")

func (r *Resolver) executePrepare(ctx context.Context, req Request) (*streamPlan, error) {
	if req.Kind == KindUpload || (req.Kind == KindLibrary && strings.HasPrefix(req.ID, "i.")) {
		link, err := r.resolveUpload(ctx, req.ID)
		if err != nil {
			return nil, err
		}
		return &streamPlan{id: req.ID, kind: planUpload, uploadURL: link, quality: "high", codec: "aac", bitRate: aacBitRate}, nil
	}

	ask := splitQuality(req.Quality)
	if ask.level == "high" && ask.atmos == "" {
		aac, err := r.resolveAAC(ctx, req.ID)
		if err != nil {
			return nil, err
		}
		return &streamPlan{id: req.ID, kind: planAAC, aac: aac, quality: "high", codec: "aac", bitRate: aacBitRate}, nil
	}

	// Audio traits need the account token only to discover the storefront when
	// the app didn't supply one. Failure leaves the traits unknown, as before.
	tok, tokErr := r.userToken(ctx, false)
	var audio audioInfo
	known := false
	if tokErr == nil {
		audio, known = r.audioOf(ctx, req.ID, tok)
	}
	noAtmos := ask.atmos != "" && known && !audio.atmos
	var lastErr error
	wrapperChecked := false
	for _, c := range candidatesFor(ask, audio, known) {
		if !wrapperChecked {
			if err := r.wrapperAvailable(ctx); err != nil {
				wrapperChecked = true
				if NoWrapper(err) {
					break
				}
				if CodeOf(err) == "setup" || CodeOf(err) == "signIn" || CodeOf(err) == "unsupported" {
					return nil, wrapError("wrapper", err)
				}
				// A wrapper that is merely unreachable does not keep AAC from playing.
				lastErr = err
				break
			}
			wrapperChecked = true
		}
		plan, err := r.prepareFairPlay(ctx, req, audio, known, c, req.Ahead)
		if err == nil {
			return plan, nil
		}
		if errors.Is(err, errCandidateMissing) {
			continue
		}
		if helperErrorCode(err) != "" {
			lastErr = err
			continue
		}
		if NoWrapper(err) {
			break
		}
		if CodeOf(err) == "setup" || CodeOf(err) == "signIn" || CodeOf(err) == "unsupported" {
			return nil, wrapError("wrapper", err)
		}
		lastErr = err
	}

	// High Efficiency, ALAC and Atmos all degrade to the web player's AAC-LC.
	aac, err := r.resolveAAC(ctx, req.ID)
	if err != nil {
		if lastErr != nil {
			return nil, wrapError("aac fallback", err)
		}
		return nil, err
	}
	return &streamPlan{id: req.ID, kind: planAAC, aac: aac, quality: "high", codec: "aac", bitRate: aacBitRate, noAtmos: noAtmos}, nil
}

func (r *Resolver) materialize(ctx context.Context, plan *streamPlan) (*Stream, error) {
	switch plan.kind {
	case planAAC:
		return r.materializeAAC(ctx, plan)
	case planUpload:
		return r.materializeUpload(ctx, plan)
	case planFairPlay:
		return &Stream{
			URL:        plan.fairplay.songQuery,
			Type:       "m4a",
			Duration:   durationSeconds(plan.seconds),
			Codec:      plan.codec,
			SampleRate: plan.sampleRate,
			BitDepth:   plan.bitDepth,
			BitRate:    plan.bitRate,
			Atmos:      plan.atmos,
			Quality:    plan.quality,
			NoAtmos:    plan.noAtmos,
			Loudness:   plan.loudness,
		}, nil
	default:
		return nil, errorf("resolve", "internal", nil, "unknown stream plan")
	}
}

// NoteAudio records catalog audio traits learned while pages were listed, so
// resolving a song needn't ask the catalog again. Apps may call it; resolution
// works without it.
func (r *Resolver) NoteAudio(id string, traits []string, enhancedHLS string) {
	a := audioInfo{master: enhancedHLS}
	for _, trait := range traits {
		switch trait {
		case "lossless":
			a.lossless = true
		case "hi-res-lossless":
			a.hiRes = true
		case "atmos":
			a.atmos = true
		}
	}
	r.rememberAudio(id, a)
}

// CanonicalHLSCodec exposes the codec spelling amhelper expects for callers
// constructing tests and diagnostics.
func CanonicalHLSCodec(codec string) string { return hls.NormalizeAudioCodec(codec) }
