package objstore

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func objectTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	mc, err := minio.New(strings.TrimPrefix(server.URL, "http://"), &minio.Options{
		Creds:        credentials.NewStaticV4("test-id", "test-key", ""),
		Region:       "us-east-1",
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Client{mc: mc, bucket: "emotes"}
}

func TestReadThroughPrimaryDeleteMarkerIsFinal(t *testing.T) {
	primary := objectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected request %s", r.Method)
		}
		w.Header().Set("x-amz-delete-marker", "true")
		w.WriteHeader(http.StatusNotFound)
	})
	stale := &fakeObjectStore{render: []byte("old"), source: []byte("old")}
	store, err := NewReadThroughStore(primary, stale, ReadThroughOptions{ReadThrough: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	present, err := store.Exists(ctx, "emote", "1x")
	if present || err != nil {
		t.Fatalf("Exists = %v, %v", present, err)
	}
	_, _, getErr := store.Get(ctx, "emote", "1x")
	_, _, openErr := store.Open(ctx, "emote", "1x")
	_, statErr := store.Stat(ctx, "emote", "1x")
	_, srcErr := store.GetSrc(ctx, "emote")
	for method, err := range map[string]error{"Get": getErr, "Open": openErr, "Stat": statErr, "GetSrc": srcErr} {
		if !errors.Is(err, errKeyDeleted) {
			t.Errorf("%s ignored the primary delete marker: %v", method, err)
		}
	}
}

func TestReadThroughBodyChangeAfterLookup(t *testing.T) {
	for _, status := range []int{http.StatusPreconditionFailed, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			primary := objectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.Header().Set("ETag", `"original"`)
					w.Header().Set("Content-Length", "8")
					w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Method != http.MethodGet || r.Header.Get("If-Match") != `"original"` {
					t.Errorf("body request %s with If-Match %q", r.Method, r.Header.Get("If-Match"))
				}
				w.WriteHeader(status)
			})
			stale := &fakeObjectStore{render: []byte("old"), source: []byte("old")}
			store, err := NewReadThroughStore(primary, stale, ReadThroughOptions{ReadThrough: true})
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			body, _, err := store.Get(ctx, "emote", "1x")
			if len(body) != 0 || err == nil || errors.Is(err, errKeyMissing) {
				t.Fatalf("render after change = %q, %v", body, err)
			}
			body, err = store.GetSrc(ctx, "emote")
			if len(body) != 0 || err == nil || errors.Is(err, errKeyMissing) {
				t.Fatalf("source after change = %q, %v", body, err)
			}
		})
	}
}
