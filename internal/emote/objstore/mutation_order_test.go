package objstore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type delayedReplica struct {
	*fakeObjectStore
	entered chan struct{}
	resume  chan struct{}
}

func (r *delayedReplica) Put(ctx context.Context, id, scale string, data []byte) error {
	if string(data) == "first" {
		close(r.entered)
		select {
		case <-r.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.fakeObjectStore.Put(ctx, id, scale, data)
}

func TestRollbackAfterOverlappingMirroredMutations(t *testing.T) {
	for _, action := range []string{"overwrite", "delete"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				primary := &fakeObjectStore{}
				replica := &delayedReplica{&fakeObjectStore{}, make(chan struct{}), make(chan struct{})}
				route, err := NewReadThroughStore(replica, primary, ReadThroughOptions{PrimarySecondary: true, DualWrite: true})
				if err != nil {
					t.Fatal(err)
				}
				results := make(chan error, 2)
				go func() { results <- route.Put(ctx, "image", "1x", []byte("first")) }()
				<-replica.entered
				go func() {
					if action == "delete" {
						results <- route.Delete(ctx, "image", "1x")
						return
					}
					results <- route.Put(ctx, "image", "1x", []byte("last"))
				}()
				synctest.Wait()
				close(replica.resume)
				for range 2 {
					if err := <-results; err != nil {
						t.Fatal(err)
					}
				}
				var want []byte
				if action == "overwrite" {
					want = []byte("last")
				}
				rollback, err := NewReadThroughStore(replica, primary, ReadThroughOptions{})
				if err != nil {
					t.Fatal(err)
				}
				got, _, err := rollback.Get(ctx, "image", "1x")
				if err != nil || !bytes.Equal(got, want) || !bytes.Equal(primary.render, want) {
					t.Fatalf("after rollback got %q, primary %q, want %q, error %v", got, primary.render, want, err)
				}
			})
		})
	}
}

func TestFailedReplicaDeleteKeepsUnversionedPrimary(t *testing.T) {
	primary := &fakeObjectStore{render: []byte("current")}
	replica := &fakeObjectStore{render: []byte("older"), deleteErr: errors.New("unavailable")}
	route, err := NewReadThroughStore(primary, replica, ReadThroughOptions{ReadThrough: true, DualWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = route.Delete(t.Context(), "image", "2x"); err == nil {
		t.Fatal("expected failed replica delete")
	}
	if primary.deletes != 0 || string(primary.render) != "current" {
		t.Fatal("lost primary object after failed replica delete")
	}
	replica.deleteErr = nil
	if err = route.Delete(t.Context(), "image", "2x"); err != nil || len(primary.render) != 0 || len(replica.render) != 0 {
		t.Fatalf("delete retry failed: %v", err)
	}
}

func TestPostgresOrdersMirroredWritesAcrossRouters(t *testing.T) {
	dsn := os.Getenv("EMOTE_OBJSTORE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	primary := &fakeObjectStore{}
	replica := &delayedReplica{&fakeObjectStore{}, make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(replica.resume) })
	defer release()
	opts := ReadThroughOptions{DualWrite: true, MutationDB: pool}
	first, err := NewReadThroughStore(primary, replica, opts)
	if err != nil {
		t.Fatal(err)
	}
	otherConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	otherConfig.ConnConfig.RuntimeParams["application_name"] = t.Name()
	otherPool, err := pgxpool.NewWithConfig(ctx, otherConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer otherPool.Close()
	defer release() // unblock outstanding writes before closing their pool on failure
	opts.MutationDB = otherPool
	other, err := NewReadThroughStore(primary, replica, opts)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	go func() { results <- first.Put(ctx, "cross-instance", "1x", []byte("first")) }()
	select {
	case <-replica.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var canFence, canMutate bool
	err = pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('streamclone.emote.migration'), 0),
    pg_try_advisory_xact_lock(hashtextextended('cross-instance/1x.webp',1886743667))`).Scan(&canFence, &canMutate)
	if err != nil || canFence || canMutate {
		t.Fatalf("pending mirrored write did not hold both locks: %v, %v, %v", canFence, canMutate, err)
	}
	go func() { results <- other.Put(ctx, "cross-instance", "1x", []byte("last")) }()
	for {
		var waiting bool
		err = pool.QueryRow(ctx, `SELECT EXISTS (
            SELECT 1 FROM pg_stat_activity
            WHERE application_name = $1 AND wait_event = 'advisory'
            AND cardinality(pg_blocking_pids(pid)) > 0
        )`, t.Name()).Scan(&waiting)
		if err != nil {
			t.Fatalf("second writer never waited for the first: %v", err)
		}
		if waiting {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	release()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if string(primary.render) != "last" || string(replica.render) != "last" {
		t.Fatal("stores disagree after overlapping writers")
	}
}
