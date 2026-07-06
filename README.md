# simpler-objects-fuse

Mount a [Simpler Objects](https://github.com/ctengel/simpler-objects) bucket
as a read-only FUSE filesystem. `ls` lists the bucket; reading a file issues
HTTP `Range` requests, so partial reads of large objects transfer only the
bytes asked for. Requests go to the locator and follow its `307` redirects to
the object servers.

## Build

Requires Go 1.25+ and FUSE (`fuse3` package on Fedora; `fusermount3` for
unprivileged mounting).

```
go build -o sofuse .
```

## Use

```
./sofuse http://locator:29164/mybucket /mnt/point
ls -l /mnt/point
cat /mnt/point/some-object
fusermount3 -u /mnt/point   # or Ctrl-C the sofuse process
```

Flags:

| flag | default | meaning |
|---|---|---|
| `--list-ttl` | `10s` | how long a cached bucket listing stays fresh (delays newly PUT objects becoming visible) |
| `--read-timeout` | `30s` | HTTP timeout per request |
| `--allow-other` | off | let other users access the mount (needs `user_allow_other` in `/etc/fuse.conf`) |
| `--debug` | off | log FUSE protocol traffic |

Objects are immutable in Simpler Objects (no overwrite, no delete), so file
attributes and kernel caches are held for minutes without risk of staleness;
only the appearance of *new* objects is delayed by `--list-ttl`.

## Behavior details

- One bucket per mount; the mountpoint root is the bucket.
- A `503` + `Retry-After` from the cluster (object mid-PUT) is retried twice
  with a capped delay, then surfaces as `EAGAIN`.
- A read past EOF (`416`) returns a normal short read.
- Files are `0444`, directories `0555`, owned by the mounting user.

## Known limitations (MVP)

- **Read-only.** Write support (PUT on close, via `Expect: 100-continue`) is
  planned; open a file for writing and you get `EROFS`.
- **No auth/TLS options yet.** Simpler Objects auth (issue #37 / PR #84) uses
  a Bearer API key at the locator plus signed redirect URLs; `--api-key` and
  `--ca-bundle` flags are planned. Go's HTTP client already strips
  `Authorization` on the cross-host redirect, matching that design.
- **Subdirectories appear empty.** The upstream API routes only single path
  segments, so nested keys can be neither listed nor fetched. Directory
  entries from the listing show up as empty directories until the API grows
  nested-path support.
- **mtimes are the mount time.** Bucket listings carry no timestamps; a
  per-file `HEAD` would make `ls -l` on a large bucket issue one request per
  object. `Last-Modified` via lazy `HEAD` is a possible future option.

## Testing

Unit and mount tests (the mount tests skip automatically where FUSE is
unavailable):

```
go test ./...
```

End-to-end against real servers, from a simpler-objects checkout:

```
OBJECT_DIRECTORY=/srv/objects uvicorn simpler_objects.object_server:app --port 29171 &
mkdir /srv/objects/testbucket
OBJECT_SERVERS=http://localhost:29171/ uvicorn simpler_objects.locator_api:app --port 29164 &
curl -L -T somefile http://localhost:29164/testbucket/somefile

./sofuse http://localhost:29164/testbucket /mnt/so &
ls -l /mnt/so
sha256sum /mnt/so/somefile somefile          # digests match
dd if=/mnt/so/somefile bs=1k skip=5 count=2  # shows up as 206s in server logs
fusermount3 -u /mnt/so
```
