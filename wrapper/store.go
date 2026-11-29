package wrapper

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// TemplateStore persists raw FairPlay /key JSON payloads across process
// restarts so players and daemons can decrypt previously seen tracks without
// waiting on the wrapper. Implementations must be safe for concurrent use.
type TemplateStore interface {
	Load(keyURI string) ([]byte, bool)
	Save(keyURI string, raw []byte) error
	Delete(keyURI string) error
}

// DefaultDirStoreMaxEntries is the default cap on cached key files kept by
// [NewDirStore] (~60 KiB each, ~120 MiB at 2000 entries).
const DefaultDirStoreMaxEntries = 2000

// DirStore is an atomic, LRU-pruned file-backed [TemplateStore]. Each key URI
// is stored under <dir>/<sha256[:16]>.json (mode 0600, directory 0700).
type DirStore struct {
	dir        string
	maxEntries int
	mu         sync.Mutex
}

// NewDirStore creates a [DirStore] in dir retaining at most maxEntries files
// (0 uses [DefaultDirStoreMaxEntries]; negative disables pruning).
func NewDirStore(dir string, maxEntries int) *DirStore {
	if maxEntries == 0 {
		maxEntries = DefaultDirStoreMaxEntries
	}
	return &DirStore{dir: dir, maxEntries: maxEntries}
}

func (s *DirStore) keyPath(keyURI string) string {
	sum := sha256.Sum256([]byte(keyURI))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16])+".json")
}

// Load reads the persisted template bytes for keyURI and updates its mtime so
// active keys are retained longest during LRU pruning.
func (s *DirStore) Load(keyURI string) ([]byte, bool) {
	if s == nil || s.dir == "" || keyURI == "" {
		return nil, false
	}
	path := s.keyPath(keyURI)
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return raw, true
}

// Save atomically writes raw for keyURI (temp file + rename) and prunes the
// oldest files if the directory exceeds maxEntries.
func (s *DirStore) Save(keyURI string, raw []byte) error {
	if s == nil || s.dir == "" || keyURI == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	path := s.keyPath(keyURI)
	tmp, err := os.CreateTemp(s.dir, ".key-*.part")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if s.maxEntries > 0 {
		s.pruneLocked()
	}
	return nil
}

// Delete removes any persisted template for keyURI.
func (s *DirStore) Delete(keyURI string) error {
	if s == nil || s.dir == "" || keyURI == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.keyPath(keyURI))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (s *DirStore) pruneLocked() {
	entries, err := os.ReadDir(s.dir)
	if err != nil || len(entries) <= s.maxEntries {
		return
	}
	type item struct {
		name string
		mod  time.Time
	}
	files := make([]item, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		if info, err := e.Info(); err == nil {
			files = append(files, item{name: e.Name(), mod: info.ModTime()})
		}
	}
	if len(files) <= s.maxEntries {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for _, f := range files[s.maxEntries:] {
		_ = os.Remove(filepath.Join(s.dir, f.name))
	}
}
