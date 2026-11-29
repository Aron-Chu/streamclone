package objstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/minio-go/v7"
)

type fakeObjectStore struct {
	render      []byte
	source      []byte
	readErr     error
	deleteErr   error
	puts        int
	sourcePuts  int
	deletes     int
	ensureCalls int
}

func (f *fakeObjectStore) Get(context.Context, string, string) ([]byte, string, error) {
	if f.readErr != nil {
		return nil, "", f.readErr
	}
	return append([]byte(nil), f.render...), "image/webp", nil
}
func (f *fakeObjectStore) Open(context.Context, string, string) (io.ReadCloser, ObjectInfo, error) {
	if f.readErr != nil {
		return nil, ObjectInfo{}, f.readErr
	}
	return io.NopCloser(bytes.NewReader(f.render)), ObjectInfo{
		Size:         int64(len(f.render)),
		ContentType:  "image/webp",
		ETag:         "fake-etag",
		LastModified: time.Unix(1, 0),
	}, nil
}
func (f *fakeObjectStore) Stat(context.Context, string, string) (ObjectInfo, error) {
	if f.readErr != nil {
		return ObjectInfo{}, f.readErr
	}
	return ObjectInfo{Size: int64(len(f.render)), ContentType: "image/webp"}, nil
}
func (f *fakeObjectStore) Exists(context.Context, string, string) (bool, error) {
	if f.readErr != nil {
		return false, f.readErr
	}
	return len(f.render) > 0, nil
}
func (f *fakeObjectStore) Put(_ context.Context, _ string, _ string, data []byte) error {
	f.puts++
	f.render = append([]byte(nil), data...)
	return nil
}
func (f *fakeObjectStore) PutSrc(_ context.Context, _ string, data []byte, _ string) error {
	f.sourcePuts++
	f.source = append([]byte(nil), data...)
	return nil
}

func (f *fakeObjectStore) GetSrc(context.Context, string) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return append([]byte(nil), f.source...), nil
}

func (f *fakeObjectStore) Delete(context.Context, string, string) error {
	f.deletes++
	if f.deleteErr == nil {
		f.render = nil
	}
	return f.deleteErr
}

func TestReadThroughStoreDeletesFallbackWhenPrimaryDeleteFails(t *testing.T) {
	local := &fakeObjectStore{}
	secondary := &fakeObjectStore{deleteErr: errors.New("primary unavailable")}
	store, err := NewReadThroughStore(local, secondary, ReadThroughOptions{PrimarySecondary: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background(), "emote", "1x"); err == nil {
		t.Fatal("expected primary delete error")
	}
	if secondary.deletes != 1 || local.deletes != 1 {
		t.Fatalf("deletes = secondary %d local %d", secondary.deletes, local.deletes)
	}
}
func (f *fakeObjectStore) EnsureBucket(context.Context, bool) error {
	f.ensureCalls++
	return nil
}

func TestReadThroughStoreFallbackReadsAndDualWrites(t *testing.T) {
	local := &fakeObjectStore{source: []byte("source"), render: []byte("render")}
	secondary := &fakeObjectStore{readErr: errKeyMissing}
	store, err := NewReadThroughStore(local, secondary, ReadThroughOptions{
		PrimarySecondary: true,
		DualWrite:        true,
		ReadThrough:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	data, err := store.GetSrc(context.Background(), "emote")
	if err != nil || string(data) != "source" {
		t.Fatalf("fallback source = %q, err %v", data, err)
	}
	body, mediaType, err := store.Get(context.Background(), "emote", "1x")
	if err != nil || string(body) != "render" || mediaType != "image/webp" {
		t.Fatalf("fallback render = %q, %q, %v", body, mediaType, err)
	}
	if secondary.sourcePuts != 0 || secondary.puts != 0 {
		t.Fatalf("fallback reads wrote source %d times and render %d times", secondary.sourcePuts, secondary.puts)
	}
	secondary.readErr = nil

	if err := store.Put(context.Background(), "emote", "1x", []byte("next")); err != nil {
		t.Fatal(err)
	}
	if secondary.puts != 1 || local.puts != 1 {
		t.Fatalf("dual writes = secondary %d local %d", secondary.puts, local.puts)
	}
	if err := store.Delete(context.Background(), "emote", "1x"); err != nil {
		t.Fatal(err)
	}
	if secondary.deletes != 1 || local.deletes != 1 {
		t.Fatalf("deletes = secondary %d local %d", secondary.deletes, local.deletes)
	}
}

// Both store instances share storage, as independent readers and writers do in a rollout.
func TestInflightFallbackStreamPreservesMutation(t *testing.T) {
	for _, mutation := range []string{"delete", "overwrite"} {
		t.Run(mutation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				replica := &fakeObjectStore{render: []byte("original")}
				primary := &fakeObjectStore{readErr: errKeyMissing}
				options := ReadThroughOptions{PrimarySecondary: true, ReadThrough: true, DualWrite: true}
				reader, err := NewReadThroughStore(replica, primary, options)
				if err != nil {
					t.Fatal(err)
				}
				stream, meta, err := reader.Open(ctx, "emote", "1x")
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				writer, err := NewReadThroughStore(replica, primary, options)
				if err != nil {
					t.Fatal(err)
				}
				var want string
				primary.readErr = nil
				if mutation == "delete" {
					err = writer.Delete(ctx, "emote", "1x")
				} else {
					want = "corrected"
					err = writer.Put(ctx, "emote", "1x", []byte(want))
				}
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(stream)
				if err != nil || string(body) != "original" || meta.ContentType != "image/webp" || meta.ETag != "fake-etag" {
					t.Fatalf("already-open response = %q, %+v, %v", body, meta, err)
				}
				synctest.Wait()
				for _, store := range []*fakeObjectStore{primary, replica} {
					if string(store.render) != want {
						t.Fatalf("after stream EOF stored %q, want %q", store.render, want)
					}
				}
			})
		})
	}
}

func TestPrimaryErrorsPropagateWithFallback(t *testing.T) {
	for _, failure := range []error{context.Canceled, errors.New("transport offline"),
		minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403},
		minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}} {
		primary := &fakeObjectStore{readErr: failure}
		replica := &fakeObjectStore{render: []byte("older"), source: []byte("older")}
		store, err := NewReadThroughStore(primary, replica, ReadThroughOptions{ReadThrough: true})
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		_, _, getErr := store.Get(ctx, "emote", "1x")
		_, _, openErr := store.Open(ctx, "emote", "1x")
		_, statErr := store.Stat(ctx, "emote", "1x")
		_, existsErr := store.Exists(ctx, "emote", "1x")
		_, srcErr := store.GetSrc(ctx, "emote")
		for method, got := range map[string]error{"Get": getErr, "Open": openErr, "Stat": statErr, "Exists": existsErr, "GetSrc": srcErr} {
			if !errors.Is(got, failure) {
				t.Errorf("%s returned %v, want %v", method, got, failure)
			}
		}
	}
}

func TestReadThroughStoreRejectsMissingPrimary(t *testing.T) {
	if _, err := NewReadThroughStore(nil, nil, ReadThroughOptions{}); err == nil {
		t.Fatal("expected missing local store error")
	}
	if _, err := NewReadThroughStore(&fakeObjectStore{}, nil, ReadThroughOptions{PrimarySecondary: true}); err == nil {
		t.Fatal("expected missing secondary primary error")
	}
}

func TestReadThroughFalseDisablesFallbackButKeepsDualWrite(t *testing.T) {
	local := &fakeObjectStore{readErr: errors.New("local unavailable")}
	secondary := &fakeObjectStore{render: []byte("stale-secondary")}
	store, err := NewReadThroughStore(local, secondary, ReadThroughOptions{
		DualWrite:   true,
		ReadThrough: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Get(context.Background(), "emote", "1x"); err == nil {
		t.Fatal("read-through disabled must not serve the secondary fallback")
	}
	local.readErr = nil
	if err := store.Put(context.Background(), "emote", "1x", []byte("next")); err != nil {
		t.Fatal(err)
	}
	if local.puts != 1 || secondary.puts != 1 {
		t.Fatalf("dual writes = local %d secondary %d, want 1 each", local.puts, secondary.puts)
	}
}
