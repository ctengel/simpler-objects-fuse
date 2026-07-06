// sofuse mounts one Simpler Objects bucket as a read-only FUSE filesystem.
//
//	sofuse [flags] http://locator:29164/mybucket /mnt/point
//
// Reads are HTTP Range requests, so partial reads of large objects fetch
// only the bytes asked for. Future work (kept out of the MVP on purpose;
// see simpler-objects issue #37 / PR #84): --api-key sending
// "Authorization: Bearer" to the locator, --ca-bundle for private-CA TLS,
// and write support (PUT with Expect: 100-continue on file close).
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/ctengel/simpler-objects-fuse/internal/soclient"
	"github.com/ctengel/simpler-objects-fuse/internal/sofs"
)

func main() {
	listTTL := flag.Duration("list-ttl", 10*time.Second,
		"how long a cached bucket listing stays fresh (delays new objects becoming visible)")
	readTimeout := flag.Duration("read-timeout", 30*time.Second,
		"HTTP timeout for a single request")
	allowOther := flag.Bool("allow-other", false,
		"allow other users to access the mount (needs user_allow_other in /etc/fuse.conf)")
	debug := flag.Bool("debug", false, "log the FUSE protocol traffic")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(),
			"Usage: %s [flags] <bucket-url> <mountpoint>\n\n"+
				"Example: %s http://localhost:29164/mybucket /mnt/so\n\nFlags:\n",
			os.Args[0], os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 2 {
		flag.Usage()
		os.Exit(2)
	}
	bucketURL, mountpoint := flag.Arg(0), flag.Arg(1)

	client, err := soclient.New(bucketURL, *readTimeout)
	if err != nil {
		log.Fatal(err)
	}

	root := sofs.NewBucketRoot(client, *listTTL)
	// Objects are immutable upstream (no overwrite, no delete), so the
	// kernel may cache attrs and entries well past the listing TTL; only
	// negative lookups need to expire quickly for new PUTs to show up.
	attrTimeout := 5 * time.Minute
	entryTimeout := 5 * time.Minute
	negativeTimeout := 2 * time.Second
	opts := &fs.Options{
		AttrTimeout:     &attrTimeout,
		EntryTimeout:    &entryTimeout,
		NegativeTimeout: &negativeTimeout,
		UID:             uint32(os.Getuid()),
		GID:             uint32(os.Getgid()),
		MountOptions: fuse.MountOptions{
			Name:       "sofuse",
			FsName:     bucketURL,
			AllowOther: *allowOther,
			Debug:      *debug,
			Options:    []string{"ro"},
		},
	}

	server, err := fs.Mount(mountpoint, root, opts)
	if err != nil {
		log.Fatalf("mount %s: %v", mountpoint, err)
	}
	log.Printf("mounted %s on %s (unmount with: fusermount3 -u %s)", bucketURL, mountpoint, mountpoint)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		log.Print("unmounting")
		if err := server.Unmount(); err != nil {
			log.Printf("unmount failed (%v); try: fusermount3 -u %s", err, mountpoint)
		}
	}()

	server.Wait()
}
