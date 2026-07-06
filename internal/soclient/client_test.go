package soclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testObject = "0123456789abcdefghijklmnopqrstuvwxyz"

// newCluster fakes an object server plus a locator that 307-redirects object
// GETs to it, mirroring the real Simpler Objects topology.
func newCluster(t *testing.T) (locatorURL string) {
	t.Helper()

	objectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mybucket/hello.txt":
			// http.ServeContent implements Range/206/416 like Starlette's
			// FileResponse does.
			http.ServeContent(w, r, "hello.txt", time.Now(), strings.NewReader(testObject))
		case "/mybucket/noranges.bin":
			// A server that ignores Range entirely.
			fmt.Fprint(w, testObject)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(objectSrv.Close)

	busyHits := 0
	locator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mybucket/":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"bucket": "mybucket", "objects": {
				"hello.txt": {"directory": false, "size": 36, "checksum": "abc123"},
				"archive":   {"directory": true, "size": null, "checksum": null}
			}}`)
		case "/mybucket/busy.bin":
			// 503 once, then redirect like a healthy replica came back.
			busyHits++
			if busyHits == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			http.Redirect(w, r, objectSrv.URL+"/mybucket/hello.txt", http.StatusTemporaryRedirect)
		case "/mybucket/stuck.bin":
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/nobucket/":
			http.NotFound(w, r)
		default:
			http.Redirect(w, r, objectSrv.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(locator.Close)
	return locator.URL
}

func newTestClient(t *testing.T, bucketURL string) *Client {
	t.Helper()
	c, err := New(bucketURL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewRejectsBadURLs(t *testing.T) {
	for _, bad := range []string{"http://host:1/", "ftp://host/bucket", "://x"} {
		if _, err := New(bad, time.Second); err == nil {
			t.Errorf("New(%q): expected error", bad)
		}
	}
	if _, err := New("http://host:1/bucket/", time.Second); err != nil {
		t.Errorf("New with trailing slash: %v", err)
	}
}

func TestListBucket(t *testing.T) {
	c := newTestClient(t, newCluster(t)+"/mybucket")
	objects, err := c.ListBucket(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f, ok := objects["hello.txt"]
	if !ok || f.Directory || f.Size == nil || *f.Size != 36 {
		t.Errorf("hello.txt: got %+v", f)
	}
	d, ok := objects["archive"]
	if !ok || !d.Directory || d.Size != nil {
		t.Errorf("archive: got %+v", d)
	}
}

func TestListBucketNotFound(t *testing.T) {
	c := newTestClient(t, newCluster(t)+"/nobucket")
	if _, err := c.ListBucket(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestReadRangeThroughRedirect(t *testing.T) {
	c := newTestClient(t, newCluster(t)+"/mybucket")
	ctx := context.Background()

	got, err := c.ReadRange(ctx, "hello.txt", 10, 5)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testObject[10:15] {
		t.Errorf("got %q, want %q", got, testObject[10:15])
	}

	// Read overlapping EOF: short result, no error.
	got, err = c.ReadRange(ctx, "hello.txt", 30, 100)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testObject[30:] {
		t.Errorf("tail read: got %q, want %q", got, testObject[30:])
	}

	// Read entirely past EOF: 416 -> empty, no error.
	got, err = c.ReadRange(ctx, "hello.txt", 1000, 10)
	if err != nil || len(got) != 0 {
		t.Errorf("past-EOF read: got %q, err %v", got, err)
	}
}

func TestReadRangeServerIgnoresRange(t *testing.T) {
	c := newTestClient(t, newCluster(t)+"/mybucket")
	got, err := c.ReadRange(context.Background(), "noranges.bin", 10, 5)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testObject[10:15] {
		t.Errorf("got %q, want %q", got, testObject[10:15])
	}
}

func TestReadRangeNotFound(t *testing.T) {
	c := newTestClient(t, newCluster(t)+"/mybucket")
	if _, err := c.ReadRange(context.Background(), "missing.txt", 0, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestReadRangeRetriesBusyReplica(t *testing.T) {
	c := newTestClient(t, newCluster(t)+"/mybucket")
	got, err := c.ReadRange(context.Background(), "busy.bin", 0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testObject[:5] {
		t.Errorf("got %q, want %q", got, testObject[:5])
	}
}

func TestReadRangeUnavailableAfterRetries(t *testing.T) {
	c := newTestClient(t, newCluster(t)+"/mybucket")
	if _, err := c.ReadRange(context.Background(), "stuck.bin", 0, 5); !errors.Is(err, ErrUnavailable) {
		t.Errorf("expected ErrUnavailable, got %v", err)
	}
}
