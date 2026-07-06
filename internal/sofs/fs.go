// Package sofs maps one Simpler Objects bucket onto a read-only FUSE
// filesystem: the mountpoint root is the bucket, regular objects are files,
// and directory entries from the listing appear as empty stub directories
// (the upstream API cannot list or fetch nested keys yet).
package sofs

import (
	"context"
	"errors"
	"hash/fnv"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/ctengel/simpler-objects-fuse/internal/soclient"
)

// BucketRoot is the root inode of the mount, backed by GET /{bucket}/.
type BucketRoot struct {
	fs.Inode

	client    *soclient.Client
	listTTL   time.Duration
	mountTime time.Time

	mu      sync.Mutex
	objects map[string]soclient.ObjectInfo
	fetched time.Time
}

// NewBucketRoot builds the root node. listTTL bounds how stale a cached
// bucket listing may be; existing objects are immutable upstream, so the TTL
// only delays newly PUT objects becoming visible.
func NewBucketRoot(client *soclient.Client, listTTL time.Duration) *BucketRoot {
	return &BucketRoot{
		client:    client,
		listTTL:   listTTL,
		mountTime: time.Now(),
	}
}

var _ = (fs.NodeReaddirer)((*BucketRoot)(nil))
var _ = (fs.NodeLookuper)((*BucketRoot)(nil))
var _ = (fs.NodeGetattrer)((*BucketRoot)(nil))

func (r *BucketRoot) listing(ctx context.Context) (map[string]soclient.ObjectInfo, syscall.Errno) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.objects != nil && time.Since(r.fetched) < r.listTTL {
		return r.objects, 0
	}
	objects, err := r.client.ListBucket(ctx)
	if err != nil {
		// Serve the previous listing rather than failing the whole
		// directory when the cluster is briefly unreachable.
		if r.objects != nil {
			return r.objects, 0
		}
		return nil, errnoFor(err)
	}
	r.objects = objects
	r.fetched = time.Now()
	return r.objects, 0
}

func (r *BucketRoot) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	objects, errno := r.listing(ctx)
	if errno != 0 {
		return nil, errno
	}
	entries := make([]fuse.DirEntry, 0, len(objects))
	for name, info := range objects {
		mode := uint32(fuse.S_IFREG)
		if info.Directory {
			mode = fuse.S_IFDIR
		}
		entries = append(entries, fuse.DirEntry{Name: name, Mode: mode, Ino: inodeNumber(name, info.Directory)})
	}
	return fs.NewListDirStream(entries), 0
}

func (r *BucketRoot) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	objects, errno := r.listing(ctx)
	if errno != 0 {
		return nil, errno
	}
	info, ok := objects[name]
	if !ok {
		return nil, syscall.ENOENT
	}
	// The bridge does not call the child's Getattr when the parent
	// implements NodeLookuper, so fill out.Attr here; the kernel caches it.
	setTimes(&out.Attr, r.mountTime)
	if info.Directory {
		out.Mode = fuse.S_IFDIR | 0o555
		child := r.NewInode(ctx, &stubDir{mtime: r.mountTime},
			fs.StableAttr{Mode: fuse.S_IFDIR, Ino: inodeNumber(name, true)})
		return child, 0
	}
	var size int64
	if info.Size != nil {
		size = *info.Size
	}
	out.Mode = fuse.S_IFREG | 0o444
	out.Size = uint64(size)
	child := r.NewInode(ctx, &objectFile{client: r.client, key: name, size: size, mtime: r.mountTime},
		fs.StableAttr{Mode: fuse.S_IFREG, Ino: inodeNumber(name, false)})
	return child, 0
}

func (r *BucketRoot) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = fuse.S_IFDIR | 0o555
	setTimes(&out.Attr, r.mountTime)
	return 0
}

// objectFile is one immutable object; reads are HTTP Range requests.
type objectFile struct {
	fs.Inode

	client *soclient.Client
	key    string
	size   int64
	mtime  time.Time
}

var _ = (fs.NodeGetattrer)((*objectFile)(nil))
var _ = (fs.NodeOpener)((*objectFile)(nil))
var _ = (fs.NodeReader)((*objectFile)(nil))

func (f *objectFile) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = fuse.S_IFREG | 0o444
	out.Size = uint64(f.size)
	setTimes(&out.Attr, f.mtime)
	return 0
}

func (f *objectFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR) != 0 {
		return nil, 0, syscall.EROFS
	}
	// No handle state; leave FOPEN flags zero so the kernel page cache and
	// readahead work across opens (object content is immutable).
	return nil, fuse.FOPEN_KEEP_CACHE, 0
}

func (f *objectFile) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	buf, err := f.client.ReadRange(ctx, f.key, off, len(dest))
	if err != nil {
		return nil, errnoFor(err)
	}
	return fuse.ReadResultData(buf), 0
}

// stubDir stands in for a directory entry in the listing. The upstream API
// routes only single path segments, so nested keys cannot be listed or read;
// the directory shows as empty until that lands upstream.
type stubDir struct {
	fs.Inode
	mtime time.Time
}

var _ = (fs.NodeGetattrer)((*stubDir)(nil))

func (d *stubDir) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = fuse.S_IFDIR | 0o555
	setTimes(&out.Attr, d.mtime)
	return 0
}

func setTimes(attr *fuse.Attr, t time.Time) {
	attr.SetTimes(&t, &t, &t)
}

// inodeNumber derives a stable inode number from the object name so repeated
// lookups resolve to the same kernel inode. Files and directories are
// prefixed differently to avoid a same-name collision.
func inodeNumber(name string, dir bool) uint64 {
	h := fnv.New64a()
	if dir {
		h.Write([]byte("d:"))
	} else {
		h.Write([]byte("f:"))
	}
	h.Write([]byte(name))
	// go-fuse reserves inode 1 for the root; avoid 0 (auto-assign) and 1.
	n := h.Sum64()
	if n <= 1 {
		n += 2
	}
	return n
}

func errnoFor(err error) syscall.Errno {
	switch {
	case errors.Is(err, soclient.ErrNotFound):
		return syscall.ENOENT
	case errors.Is(err, soclient.ErrUnavailable):
		return syscall.EAGAIN
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return syscall.EINTR
	default:
		return syscall.EIO
	}
}
