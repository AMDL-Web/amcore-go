package playback

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	aacCacheEntries      = 3000
	widevineCacheEntries = 3000
	audioCacheFor        = 7 * 24 * time.Hour
	noAudioCacheFor      = 7 * 24 * time.Hour
	stateFileName        = "playback.json"
)

func (r *Resolver) loadState() {
	if r.cacheDir == "" {
		return
	}
	path := filepath.Join(r.cacheDir, stateFileName)
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return
	}
	var st state
	if json.Unmarshal(raw, &st) != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if st.AAC != nil {
		r.state.AAC = st.AAC
	}
	if len(st.AACOrder) != 0 {
		r.state.AACOrder = st.AACOrder
	} else {
		for id := range r.state.AAC {
			r.state.AACOrder = append(r.state.AACOrder, id)
		}
		sort.Strings(r.state.AACOrder)
	}
	if st.Widevine != nil {
		r.state.Widevine = st.Widevine
	}
	if len(st.WidevineOrder) != 0 {
		r.state.WidevineOrder = st.WidevineOrder
	} else {
		for id := range r.state.Widevine {
			r.state.WidevineOrder = append(r.state.WidevineOrder, id)
		}
		sort.Strings(r.state.WidevineOrder)
	}
	now := time.Now().UnixMilli()
	if st.Audio != nil {
		for id, a := range st.Audio {
			if now-a.At < audioCacheFor.Milliseconds() {
				r.state.Audio[id] = a
			}
		}
	}
	if st.NoAudio != nil {
		for key, at := range st.NoAudio {
			if now-at < noAudioCacheFor.Milliseconds() {
				r.state.NoAudio[key] = at
			}
		}
	}
	r.statePath = path
}

func (r *Resolver) saveStateLocked() {
	if r.cacheDir == "" {
		return
	}
	path := r.statePath
	if path == "" {
		path = filepath.Join(r.cacheDir, stateFileName)
		r.statePath = path
	}
	raw, err := json.Marshal(r.state)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp := path + ".part"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func (r *Resolver) cachedAAC(id string) (aacEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ent, ok := r.state.AAC[id]
	return ent, ok
}

func (r *Resolver) rememberAAC(id string, ent aacEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.AAC == nil {
		r.state.AAC = map[string]aacEntry{}
	}
	if _, existed := r.state.AAC[id]; !existed {
		r.state.AACOrder = append(r.state.AACOrder, id)
	}
	r.state.AAC[id] = ent
	for len(r.state.AACOrder) > aacCacheEntries {
		old := r.state.AACOrder[0]
		r.state.AACOrder = r.state.AACOrder[1:]
		delete(r.state.AAC, old)
	}
	r.saveStateLocked()
}

func (r *Resolver) cachedWidevine(kid string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key, ok := r.state.Widevine[kid]
	return key, ok
}

func (r *Resolver) rememberWidevine(kid, key string) {
	if kid == "" || key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.Widevine == nil {
		r.state.Widevine = map[string]string{}
	}
	if _, existed := r.state.Widevine[kid]; !existed {
		r.state.WidevineOrder = append(r.state.WidevineOrder, kid)
	}
	r.state.Widevine[kid] = key
	for len(r.state.WidevineOrder) > widevineCacheEntries {
		old := r.state.WidevineOrder[0]
		r.state.WidevineOrder = r.state.WidevineOrder[1:]
		delete(r.state.Widevine, old)
	}
	r.saveStateLocked()
}

func (r *Resolver) forgetAAC(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.state.AAC[id]; !ok {
		return
	}
	delete(r.state.AAC, id)
	for i, x := range r.state.AACOrder {
		if x == id {
			r.state.AACOrder = append(r.state.AACOrder[:i], r.state.AACOrder[i+1:]...)
			break
		}
	}
	r.saveStateLocked()
}

type audioInfo struct {
	lossless bool
	hiRes    bool
	atmos    bool
	master   string
}

func (r *Resolver) cachedAudio(id string) (audioInfo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.state.Audio[id]
	if !ok || time.Now().UnixMilli()-a.At >= audioCacheFor.Milliseconds() {
		return audioInfo{}, false
	}
	return audioInfo{lossless: a.Lossless, hiRes: a.HiRes, atmos: a.Atmos, master: a.Master}, true
}

func (r *Resolver) rememberAudio(id string, a audioInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Audio[id] = audioEntry{
		Lossless: a.lossless,
		HiRes:    a.hiRes,
		Atmos:    a.atmos,
		Master:   a.master,
		At:       time.Now().UnixMilli(),
	}
	r.saveStateLocked()
}

func negativeKey(id, quality string) string { return id + "/" + quality }

func (r *Resolver) noAudioKnown(id, quality string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.state.NoAudio[negativeKey(id, quality)]
	return ok && time.Now().UnixMilli()-at < noAudioCacheFor.Milliseconds()
}

func (r *Resolver) rememberNoAudio(id, quality string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.NoAudio[negativeKey(id, quality)] = time.Now().UnixMilli()
	r.saveStateLocked()
}
