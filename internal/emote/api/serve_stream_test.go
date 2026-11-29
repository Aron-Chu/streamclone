package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"streamclone/internal/emote/objstore"
	"streamclone/internal/emote/store"
)

func TestServeEmoteAsset(t *testing.T) {
	const body = "corrected image"
	for _, tc := range []struct {
		name         string
		headStatus   int
		bucketStatus int
		bodyStatus   int
		deleteMarker bool
		ifNoneMatch  string
		wantStatus   int
		wantBodyGET  bool
		wantLookup   bool
	}{
		{name: "current asset", headStatus: 200, bodyStatus: 200, wantStatus: 200, wantBodyGET: true, wantLookup: true},
		{name: "old ETag gets new bytes", headStatus: 200, bodyStatus: 200, ifNoneMatch: `"previous"`, wantStatus: 200, wantBodyGET: true, wantLookup: true},
		{name: "current ETag avoids body", headStatus: 200, ifNoneMatch: `W/"current"`, wantStatus: 304, wantLookup: true},
		{name: "true miss redirects to provider", headStatus: 404, wantStatus: 302, wantLookup: true},
		{name: "missing bucket fails closed", headStatus: 404, bucketStatus: 404, wantStatus: 503},
		{name: "inaccessible bucket fails closed", headStatus: 404, bucketStatus: 403, wantStatus: 503},
		{name: "primary delete is final", headStatus: 404, deleteMarker: true, ifNoneMatch: `"previous"`, wantStatus: 404},
		{name: "denied primary fails closed", headStatus: 403, wantStatus: 503},
		{name: "overwrite after HEAD", headStatus: 200, bodyStatus: 412, wantStatus: 503, wantBodyGET: true},
		{name: "delete after HEAD", headStatus: 200, bodyStatus: 404, wantStatus: 503, wantBodyGET: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan string, 8)
			s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("location") {
					_, _ = io.WriteString(w, "<LocationConstraint>us-east-1</LocationConstraint>")
					return
				}
				if r.Method == http.MethodHead && strings.TrimSuffix(r.URL.Path, "/") == "/emote-bucket" {
					if tc.bucketStatus != 0 {
						w.WriteHeader(tc.bucketStatus)
					}
					return
				}
				calls <- r.Method
				if r.URL.Path != "/emote-bucket/emotes/id/1x.webp" {
					t.Errorf("object path = %q", r.URL.Path)
				}
				switch r.Method {
				case http.MethodHead:
					if tc.deleteMarker {
						w.Header().Set("x-amz-delete-marker", "true")
					}
					if tc.headStatus == 200 {
						w.Header().Set("Content-Type", "image/webp")
						w.Header().Set("Content-Length", strconv.Itoa(len(body)))
						w.Header().Set("ETag", `"current"`)
						w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
					}
					w.WriteHeader(tc.headStatus)
				case http.MethodGet:
					if r.Header.Get("If-Match") != `"current"` {
						t.Errorf("If-Match = %q", r.Header.Get("If-Match"))
					}
					if tc.bodyStatus == 200 {
						w.Header().Set("Content-Type", "image/webp")
						w.Header().Set("Content-Length", strconv.Itoa(len(body)))
						w.Header().Set("ETag", `"current"`)
						w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
						_, _ = io.WriteString(w, body)
					} else {
						http.Error(w, "object changed", tc.bodyStatus)
					}
				default:
					t.Errorf("unexpected method %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(s3.Close)
			client, err := objstore.New(strings.TrimPrefix(s3.URL, "http://"), "test-id", "test-key", "emote-bucket", "emotes", false)
			if err != nil {
				t.Fatal(err)
			}
			h := New(nil, client, nil, nil, nil, "")
			lookedUp := false
			h.getAssetEmote = func(context.Context, string) (*store.Emote, error) {
				lookedUp = true
				return &store.Emote{ID: "id", Provider: "bttv", ProviderEmoteID: "provider-id"}, nil
			}
			router := chi.NewRouter()
			h.Routes(router)
			req := httptest.NewRequest(http.MethodGet, "/emotes/id/1x.webp", nil)
			req.Header.Set("If-None-Match", tc.ifNoneMatch)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			close(calls)
			gotGET := false
			for method := range calls {
				gotGET = gotGET || method == http.MethodGet
			}
			if rec.Code != tc.wantStatus || gotGET != tc.wantBodyGET || lookedUp != tc.wantLookup {
				t.Fatalf("status=%d, body GET=%t, metadata lookup=%t", rec.Code, gotGET, lookedUp)
			}
			if tc.wantStatus == 200 && (rec.Body.String() != body || rec.Header().Get("ETag") != `"current"`) {
				t.Fatalf("body=%q ETag=%q", rec.Body.String(), rec.Header().Get("ETag"))
			}
			if tc.wantStatus == 304 && (rec.Body.Len() != 0 || rec.Header().Get("ETag") != `"current"`) {
				t.Fatalf("304 body=%q ETag=%q", rec.Body.String(), rec.Header().Get("ETag"))
			}
			if tc.wantStatus == 302 && !strings.Contains(rec.Header().Get("Location"), "provider-id") {
				t.Fatalf("provider redirect = %q", rec.Header().Get("Location"))
			}
			wantCache := "public, no-cache"
			if tc.wantStatus >= 400 {
				wantCache = "no-store"
				if rec.Header().Get("Location") != "" || rec.Header().Get("ETag") != "" {
					t.Fatal("error response leaked a redirect or stale validator")
				}
			}
			if got := rec.Header().Get("Cache-Control"); got != wantCache {
				t.Fatalf("cache control = %q", got)
			}
		})
	}
}

type interruptedAssetStore struct{ objstore.Store }

func (interruptedAssetStore) Open(context.Context, string, string) (io.ReadCloser, objstore.ObjectInfo, error) {
	reader := io.MultiReader(strings.NewReader("partial"), failingAssetReader{})
	return io.NopCloser(reader), objstore.ObjectInfo{Size: 22, ContentType: "image/webp"}, nil
}

type failingAssetReader struct{}

func (failingAssetReader) Read([]byte) (int, error) { return 0, errors.New("interrupted stream") }

func TestServeEmoteAssetAbortsIncompleteResponse(t *testing.T) {
	h := New(nil, interruptedAssetStore{}, nil, nil, nil, "")
	h.getAssetEmote = func(context.Context, string) (*store.Emote, error) { return &store.Emote{}, nil }
	router := chi.NewRouter()
	h.Routes(router)
	server := httptest.NewServer(router)
	defer server.Close()
	resp, err := server.Client().Get(server.URL + "/emotes/id/1x.webp")
	if err != nil {
		return // net/http closed the connection before flushing headers
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("client accepted an incomplete response")
	}
}
