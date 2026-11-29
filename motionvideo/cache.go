package motionvideo

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Cache stores fetched animated-cover MP4 files on disk under a byte-size limit
// with LRU eviction tracked by file modification time.
type Cache struct {
	dir   string
	limit int64
	mu    sync.Mutex
}

// NewCache creates a disk cache in dir bounded to limit bytes (limit <= 0
// disables size-based eviction).
func NewCache(dir string, limit int64) *Cache {
	return &Cache{dir: dir, limit: limit}
}

// Path returns the deterministic cache file path for key.
func (c *Cache) Path(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:16])+".mp4")
}

// Get returns the cached MP4 bytes for key and refreshes its LRU timestamp.
func (c *Cache) Get(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	p := c.Path(key)
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return b, true
}

// GetPath returns the on-disk path of a cached MP4 for key if present and
// non-empty, refreshing its LRU timestamp. Callers can pass this path straight
// to PlayFile without copying the video into memory.
func (c *Cache) GetPath(key string) (string, bool) {
	if c == nil {
		return "", false
	}
	p := c.Path(key)
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return p, true
}

// Put atomically writes b for key and trims the cache to its byte limit.
func (c *Cache) Put(key string, b []byte) error {
	if c == nil {
		return nil
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(c.dir, ".tmp-*.part")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, c.Path(key)); err != nil {
		return err
	}
	cleanup = false
	c.Trim()
	return nil
}

// PutReader streams r into a temporary file, atomically publishes it under key,
// trims the cache to its byte limit, and returns the resulting file path.
func (c *Cache) PutReader(key string, r io.Reader) (string, error) {
	if c == nil {
		return "", nil
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(c.dir, ".tmp-*.part")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return "", err
	}
	dst := c.Path(key)
	if err := os.Rename(tmp, dst); err != nil {
		return "", err
	}
	cleanup = false
	c.Trim()
	return dst, nil
}

// Trim evicts the least-recently-used .mp4 entries until the cache is within
// its byte limit, and sweeps stale temporary .part files older than 10 minutes.
func (c *Cache) Trim() {
	if c == nil || c.limit <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type file struct {
		path string
		size int64
		used time.Time
	}
	var files []file
	var total int64
	staleCutoff := time.Now().Add(-10 * time.Minute)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		name := e.Name()
		full := filepath.Join(c.dir, name)
		if strings.HasSuffix(name, ".part") {
			if info.ModTime().Before(staleCutoff) {
				_ = os.Remove(full)
			}
			continue
		}
		files = append(files, file{full, info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= c.limit {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].used.Before(files[j].used) })
	for _, f := range files {
		if total <= c.limit {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
}
