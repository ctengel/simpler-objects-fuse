package sofs

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/ctengel/simpler-objects-fuse/internal/soclient"
)

const testObject = "0123456789abcdefghijklmnopqrstuvwxyz"

// mountTestBucket fakes a locator (307-redirecting to a fake object server)
// and mounts it at a temp dir. Skips the test if FUSE is unavailable.
func mountTestBucket(t *testing.T) string {
	t.Helper()

	objectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mybucket/hello.txt" {
			http.ServeContent(w, r, "hello.txt", time.Now(), strings.NewReader(testObject))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(objectSrv.Close)

	locator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mybucket/" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"bucket": "mybucket", "objects": {
				"hello.txt": {"directory": false, "size": %d, "checksum": "abc"},
				"archive":   {"directory": true, "size": null, "checksum": null}
			}}`, len(testObject))
			return
		}
		http.Redirect(w, r, objectSrv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(locator.Close)

	client, err := soclient.New(locator.URL+"/mybucket", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	mnt := t.TempDir()
	sec := time.Second
	server, err := fs.Mount(mnt, NewBucketRoot(client, 10*time.Second), &fs.Options{
		AttrTimeout:  &sec,
		EntryTimeout: &sec,
		UID:          uint32(os.Getuid()),
		GID:          uint32(os.Getgid()),
		MountOptions: fuse.MountOptions{Name: "sofuse-test"},
	})
	if err != nil {
		t.Skipf("cannot mount FUSE filesystem here: %v", err)
	}
	t.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			t.Logf("unmount: %v", err)
		}
		server.Wait()
	})
	return mnt
}

func TestReaddir(t *testing.T) {
	mnt := mountTestBucket(t)
	entries, err := os.ReadDir(mnt)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{} // name -> isDir
	for _, e := range entries {
		got[e.Name()] = e.IsDir()
	}
	want := map[string]bool{"hello.txt": false, "archive": true}
	if len(got) != len(want) || got["hello.txt"] != false || got["archive"] != true {
		t.Errorf("ReadDir: got %v, want %v", got, want)
	}
}

func TestStat(t *testing.T) {
	mnt := mountTestBucket(t)
	fi, err := os.Stat(filepath.Join(mnt, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != int64(len(testObject)) {
		t.Errorf("size: got %d, want %d", fi.Size(), len(testObject))
	}
	if fi.Mode().Perm() != 0o444 {
		t.Errorf("perm: got %v, want 0444", fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(mnt, "nope.txt")); !os.IsNotExist(err) {
		t.Errorf("missing file: got %v, want ENOENT", err)
	}
}

func TestReadWholeFile(t *testing.T) {
	mnt := mountTestBucket(t)
	data, err := os.ReadFile(filepath.Join(mnt, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != testObject {
		t.Errorf("got %q, want %q", data, testObject)
	}
}

func TestReadAtOffset(t *testing.T) {
	mnt := mountTestBucket(t)
	f, err := os.Open(filepath.Join(mnt, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, 5)
	if _, err := f.ReadAt(buf, 10); err != nil {
		t.Fatal(err)
	}
	if string(buf) != testObject[10:15] {
		t.Errorf("got %q, want %q", buf, testObject[10:15])
	}
}

func TestStubDirIsEmpty(t *testing.T) {
	mnt := mountTestBucket(t)
	entries, err := os.ReadDir(filepath.Join(mnt, "archive"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("stub dir: got %d entries, want 0", len(entries))
	}
}

func TestWriteRejected(t *testing.T) {
	mnt := mountTestBucket(t)
	if _, err := os.OpenFile(filepath.Join(mnt, "hello.txt"), os.O_WRONLY, 0); err == nil {
		t.Error("opening for write should fail on a read-only filesystem")
	}
}
