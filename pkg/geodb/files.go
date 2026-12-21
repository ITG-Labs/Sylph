package geodb

import (
	"context"
	"os"
	"path/filepath"
)

type Snapshot struct {
	SHA256  string
	Size    int64
	Path    string
	Catalog Catalog
}

func Fetch(ctx context.Context, dir, kind, url, checksumURL string) (Snapshot, error) {
	return Downloader{}.fetch(ctx, dir, kind, url, checksumURL)
}

func (d Downloader) fetch(ctx context.Context, dir, kind, url, checksumURL string) (Snapshot, error) {
	snap, err := d.Stage(ctx, dir, kind, url, checksumURL)
	if err != nil {
		return Snapshot{}, err
	}
	defer os.Remove(snap.Path)
	path := filepath.Join(dir, snap.SHA256+".dat")
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if err := os.Rename(snap.Path, path); err != nil {
		return Snapshot{}, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return Snapshot{}, err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return Snapshot{}, err
	}
	snap.Path = path
	return snap, nil
}

func (d Downloader) Stage(ctx context.Context, dir, kind, url, checksumURL string) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return Snapshot{}, err
	}
	tmp, err := os.CreateTemp(dir, ".geo-*.tmp")
	if err != nil {
		return Snapshot{}, err
	}
	snap, err := d.download(ctx, tmp, kind, url, checksumURL)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return Snapshot{}, err
	}
	return snap, nil
}
