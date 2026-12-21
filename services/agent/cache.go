package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/ITG-Labs/sylph/pkg/noderoute"
)

type Cache struct {
	Version     int64              `json:"version"`
	PerInbound  bool               `json:"per_inbound"`
	XHTTP       bool               `json:"xhttp"`
	Users       []SyncUser         `json:"users"`
	Inbounds    []Inbound          `json:"inbounds"`
	Routing     *noderoute.Profile `json:"routing,omitempty"`
	ServiceKeys []string           `json:"service_keys,omitempty"`
	Geo         *SyncGeo           `json:"geo,omitempty"`
}

func (c *Cache) removeRetiredInbounds() bool {
	retired := make(map[string]bool)
	c.Inbounds = slices.DeleteFunc(c.Inbounds, func(in Inbound) bool {
		if in.Reality == nil || in.Reality.Dest != "selfsteal" {
			return false
		}
		retired[in.Tag] = true
		return true
	})
	if len(retired) == 0 {
		return false
	}
	users := c.Users[:0]
	for _, u := range c.Users {
		if len(u.Inbounds) > 0 {
			u.Inbounds = slices.DeleteFunc(u.Inbounds, func(tag string) bool { return retired[tag] })
			if len(u.Inbounds) == 0 {
				continue
			}
		}
		users = append(users, u)
	}
	c.Users = users
	return true
}

func LoadCache(path string) (*Cache, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Cache{Version: -1}, nil
		}
		return nil, fmt.Errorf("read cache: %w", err)
	}
	var c Cache
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse cache: %w", err)
	}
	return &c, nil
}

func SaveCache(path string, c *Cache) error {
	return writeJSONAtomic(path, c)
}

var fsync = func(f *os.File) error { return f.Sync() }

const (
	stateFileMode os.FileMode = 0o600
	xrayFileMode  os.FileMode = 0o640
)

func writeJSONAtomic(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	return writeFileAtomic(path, data, stateFileMode)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := writeSynced(tmp, data, mode); err != nil {
		return err
	}
	return publishSynced(tmp, path)
}

func publishSynced(tmp, path string) error {
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	return syncDir(filepath.Dir(path))
}

func writeSynced(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return fmt.Errorf("chmod tmp: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := fsync(f); err != nil {
		f.Close()
		return fmt.Errorf("sync tmp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close tmp: %w", err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open state dir: %w", err)
	}
	defer d.Close()
	if err := fsync(d); err != nil {
		return fmt.Errorf("sync state dir: %w", err)
	}
	return nil
}
