package service

import (
	"context"
	"errors"

	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

func (s *Service) EnableManagedGeo() {
	s.store.EnableManagedGeo()
}

func (s *Service) checkGeoTransition(ctx context.Context, scope string) error {
	if !s.store.ManagedGeo() {
		return nil
	}
	active, err := s.store.GeoActive(ctx, scope)
	if err != nil {
		return err
	}
	if !active {
		return geoWriteError(store.ErrGeoPending)
	}
	return nil
}

func geoWriteError(err error) error {
	var fe *noderoute.FieldError
	switch {
	case errors.Is(err, store.ErrGeoPending), errors.Is(err, store.ErrGeoManaged):
		return &ConflictError{Field: "geo", Message: err.Error()}
	case errors.Is(err, store.ErrStaleRevision):
		return &ConflictError{Field: "revision", Message: "the document changed: reload it"}
	case errors.As(err, &fe):
		return fieldErr(fe.Field, fe.Message)
	}
	return err
}
