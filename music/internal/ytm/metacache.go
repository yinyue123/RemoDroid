package ytm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// MetaCache persists YouTube Music JSON responses (library lists, artist/album/playlist details)
// in memory and on disk so clients can get instant cached responses while refreshing in the background.
type MetaCache struct {
	dir string
	mu  sync.RWMutex
	mem map[string]json.RawMessage
}

func NewMetaCache(dir string) *MetaCache {
	_ = os.MkdirAll(dir, 0755)
	return &MetaCache{
		dir: dir,
		mem: map[string]json.RawMessage{},
	}
}

func (c *MetaCache) filePath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:16])+".json")
}

func (c *MetaCache) Get(key string) (json.RawMessage, bool) {
	c.mu.RLock()
	if raw, ok := c.mem[key]; ok && len(raw) > 0 {
		c.mu.RUnlock()
		return raw, true
	}
	c.mu.RUnlock()

	b, err := os.ReadFile(c.filePath(key))
	if err != nil || len(b) == 0 {
		return nil, false
	}
	raw := json.RawMessage(b)
	c.mu.Lock()
	c.mem[key] = raw
	c.mu.Unlock()
	return raw, true
}

func (c *MetaCache) Set(key string, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	raw := json.RawMessage(b)
	c.mu.Lock()
	c.mem[key] = raw
	c.mu.Unlock()

	if c.dir != "" {
		p := c.filePath(key)
		tmp := p + ".tmp"
		if os.WriteFile(tmp, b, 0644) == nil {
			_ = os.Rename(tmp, p)
		}
	}
	return b, nil
}
