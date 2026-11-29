package objstore

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"streamclone/internal/metrics"
)

type ReadThroughOptions struct {
	// MutationDB coordinates mirrored writes across service processes. Without a
	// database the router serializes writes only within its own instance.
	MutationDB       *pgxpool.Pool
	PrimarySecondary bool
	DualWrite        bool
	ReadThrough      bool
}

// Fallback reads never write storage. Only explicit mutations and the migration
// copy may change objects, even if an old stream finishes after a correction.
type ReadThroughStore struct {
	localMutation chan struct{}
	local         Store
	secondary     Store
	primary       Store
	fallback      Store
	opts          ReadThroughOptions
}

func NewReadThroughStore(local, secondary Store, opts ReadThroughOptions) (*ReadThroughStore, error) {
	if local == nil {
		return nil, errors.New("emote object store: local store is required")
	}
	store := &ReadThroughStore{
		localMutation: make(chan struct{}, 1),
		local:         local,
		secondary:     secondary,
		primary:       local,
		opts:          opts,
	}
	if opts.PrimarySecondary {
		if secondary == nil {
			return nil, errors.New("emote object store: secondary primary requested without secondary store")
		}
		store.primary = secondary
		if opts.ReadThrough {
			store.fallback = local
		}
	} else if secondary != nil && opts.ReadThrough {
		store.fallback = secondary
	}
	return store, nil
}

func (s *ReadThroughStore) replicaStore() Store {
	if s == nil || s.secondary == nil {
		return nil
	}
	if s.opts.PrimarySecondary {
		return s.local
	}
	return s.secondary
}

func (s *ReadThroughStore) Get(ctx context.Context, id, scale string) ([]byte, string, error) {
	data, contentType, err := s.primary.Get(ctx, id, scale)
	if s.fallback == nil || !errors.Is(err, errKeyMissing) {
		return data, contentType, err
	}
	data, contentType, fallbackErr := s.fallback.Get(ctx, id, scale)
	if fallbackErr != nil {
		metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("render_fallback", "error").Inc()
		return nil, "", fmt.Errorf("emote object read primary: %v; fallback: %w", err, fallbackErr)
	}
	metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("render_fallback", "success").Inc()
	return data, contentType, nil
}

func (s *ReadThroughStore) Open(ctx context.Context, id, scale string) (io.ReadCloser, ObjectInfo, error) {
	rc, info, err := s.primary.Open(ctx, id, scale)
	if s.fallback == nil || !errors.Is(err, errKeyMissing) {
		return rc, info, err
	}
	rc, info, fallbackErr := s.fallback.Open(ctx, id, scale)
	if fallbackErr != nil {
		metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("render_stream_fallback", "error").Inc()
		return nil, ObjectInfo{}, fmt.Errorf("emote object open primary: %v; fallback: %w", err, fallbackErr)
	}
	metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("render_stream_fallback", "success").Inc()
	return rc, info, nil
}

func (s *ReadThroughStore) Stat(ctx context.Context, id, scale string) (ObjectInfo, error) {
	info, err := s.primary.Stat(ctx, id, scale)
	if s.fallback == nil || !errors.Is(err, errKeyMissing) {
		return info, err
	}
	info, fallbackErr := s.fallback.Stat(ctx, id, scale)
	if fallbackErr != nil {
		return ObjectInfo{}, fmt.Errorf("emote object stat primary: %v; fallback: %w", err, fallbackErr)
	}
	return info, nil
}

func (s *ReadThroughStore) Exists(ctx context.Context, id, scale string) (bool, error) {
	if s.fallback == nil {
		return s.primary.Exists(ctx, id, scale)
	}
	// Stat retains the difference between an uncopied object and a delete marker.
	_, err := s.Stat(ctx, id, scale)
	return objectExists(err)
}

// A and B must reach both stores in the same order before either is promoted.
// A failed mirror is returned to the caller and must be reconciled before rollback.
func (s *ReadThroughStore) withMutation(ctx context.Context, key string, apply func() error) error {
	if s.opts.MutationDB == nil {
		select {
		case s.localMutation <- struct{}{}:
			defer func() { <-s.localMutation }()
			return apply()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return pgx.BeginFunc(ctx, s.opts.MutationDB, func(tx pgx.Tx) error {
		// A stable namespace also lets a release fence all participating writers.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext('streamclone.emote.migration'), 0)"); err != nil {
			return fmt.Errorf("lock emote migration: %w", err)
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 1886743667))", key); err != nil {
			return fmt.Errorf("lock emote object: %w", err)
		}
		return apply()
	})
}

func (s *ReadThroughStore) putBoth(ctx context.Context, key, operation string, put func(Store) error) error {
	replica := s.replicaStore()
	if !s.opts.DualWrite || replica == nil {
		return put(s.primary)
	}
	return s.withMutation(ctx, key, func() error {
		if err := put(s.primary); err != nil {
			return err
		}
		if err := put(replica); err != nil {
			metrics.EmoteObjectStoreMigrationOperations.WithLabelValues(operation, "error").Inc()
			return fmt.Errorf("emote object replica write: %w", err)
		}
		metrics.EmoteObjectStoreMigrationOperations.WithLabelValues(operation, "success").Inc()
		return nil
	})
}

func (s *ReadThroughStore) Put(ctx context.Context, id, scale string, data []byte) error {
	return s.putBoth(ctx, id+"/"+scale+".webp", "render_dual_write", func(store Store) error {
		return store.Put(ctx, id, scale, data)
	})
}

func (s *ReadThroughStore) PutSrc(ctx context.Context, id string, data []byte, contentType string) error {
	return s.putBoth(ctx, id+"/src", "source_dual_write", func(store Store) error {
		return store.PutSrc(ctx, id, data, contentType)
	})
}

func (s *ReadThroughStore) GetSrc(ctx context.Context, id string) ([]byte, error) {
	data, err := s.primary.GetSrc(ctx, id)
	if s.fallback == nil || !errors.Is(err, errKeyMissing) {
		return data, err
	}
	data, fallbackErr := s.fallback.GetSrc(ctx, id)
	if fallbackErr != nil {
		metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("source_fallback", "error").Inc()
		return nil, fmt.Errorf("emote source read primary: %v; fallback: %w", err, fallbackErr)
	}
	metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("source_fallback", "success").Inc()
	return data, nil
}

func (s *ReadThroughStore) Delete(ctx context.Context, id, scale string) error {
	replica := s.replicaStore()
	if replica == nil {
		return s.primary.Delete(ctx, id, scale)
	}
	// Removing the fallback first prevents a plain miss on an unversioned
	// primary from exposing a stale replica if the replica delete fails.
	return s.withMutation(ctx, id+"/"+scale+".webp", func() error {
		if err := replica.Delete(ctx, id, scale); err != nil {
			metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("render_dual_delete", "error").Inc()
			return fmt.Errorf("emote object replica delete: %w", err)
		}
		if err := s.primary.Delete(ctx, id, scale); err != nil {
			metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("render_dual_delete", "error").Inc()
			return fmt.Errorf("emote object primary delete: %w", err)
		}
		metrics.EmoteObjectStoreMigrationOperations.WithLabelValues("render_dual_delete", "success").Inc()
		return nil
	})
}

func (s *ReadThroughStore) EnsureBucket(ctx context.Context, publicRead bool) error {
	if err := s.local.EnsureBucket(ctx, publicRead); err != nil {
		return err
	}
	if s.secondary != nil {
		if err := s.secondary.EnsureBucket(ctx, false); err != nil {
			return fmt.Errorf("emote object secondary bucket: %w", err)
		}
	}
	return nil
}
