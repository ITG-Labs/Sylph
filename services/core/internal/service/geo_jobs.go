package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

const (
	geoDownloadFailed    = "Geo download or validation failed"
	geoPublicationFailed = "Geo publication failed"
	geoRevisionChanged   = "Source revision changed"
)

type geoWorker struct {
	svc   *Service
	dir   string
	fetch func(context.Context, string, string, string, string) (geodb.Snapshot, error)
	srs   func(context.Context) (clientroute.Tags, error)
}

func (s *Service) RunGeoJobs(ctx context.Context, dir string) error {
	client := geodb.PublicClient(nil, geodb.PublicAddr)
	defer client.CloseIdleConnections()
	w := geoWorker{svc: s, dir: dir, fetch: geodb.Fetch, srs: func(ctx context.Context) (clientroute.Tags, error) {
		return fetchGeoTags(ctx, client, maxGeoTagsZip)
	}}
	err := w.run(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (w geoWorker) run(ctx context.Context) error {
	if err := os.MkdirAll(w.dir, 0700); err != nil {
		return err
	}
	if err := w.svc.store.RecoverGeo(ctx); err != nil {
		return err
	}
	var nextCleanup time.Time
	for ctx.Err() == nil {
		if time.Now().After(nextCleanup) {
			if err := w.cleanup(ctx); err != nil {
				return err
			}
			nextCleanup = time.Now().Add(time.Minute)
		}
		j, err := w.svc.store.ClaimGeo(ctx)
		if err != nil {
			return err
		}
		if j == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
			}
			continue
		}
		if err := w.process(ctx, j); err != nil {
			return err
		}
		nextCleanup = time.Time{}
	}
	return nil
}

func (w geoWorker) process(ctx context.Context, j *store.GeoJob) error {
	st := w.svc.store
	snap, err := w.fetch(ctx, w.dir, j.Kind, j.URL, j.SHA256URL)
	if err != nil {
		return st.FailGeo(ctx, j.ID, geoDownloadFailed)
	}
	var update *store.SRSUpdate
	if j.Scope == "client" {
		ready, err := st.HasClientPeer(ctx, j.SourceID)
		if err != nil {
			return err
		}
		if ready {
			update = &store.SRSUpdate{}
			if tags, err := w.srs(ctx); err == nil {
				update.Tags, _, err = w.svc.prepareClientTags(ctx, tags)
				var invalid *FieldError
				if err != nil && !errors.As(err, &invalid) {
					w.svc.log.ErrorContext(ctx, "geo_srs_preparation_failed", "job_id", j.ID)
					return st.FailGeo(ctx, j.ID, geoPublicationFailed)
				}
			}
		}
	}
	if err := st.PublishGeoResult(ctx, j.ID, snap, update); err != nil {
		reason := geoPublicationFailed
		if errors.Is(err, store.ErrStaleRevision) {
			reason = geoRevisionChanged
		}
		return st.FailGeo(ctx, j.ID, reason)
	}
	return nil
}

var managedGeoFile = regexp.MustCompile(`^([0-9a-f]{64}\.dat|\.geo-.+\.tmp)$`)

func (w geoWorker) cleanup(ctx context.Context) error {
	keep, err := w.svc.store.GeoFilesInUse(ctx)
	if err != nil {
		return err
	}
	files, err := os.ReadDir(w.dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if !file.Type().IsRegular() || keep[file.Name()] || !managedGeoFile.MatchString(file.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(w.dir, file.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
