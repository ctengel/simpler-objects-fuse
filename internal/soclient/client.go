// Package soclient is a minimal read-only HTTP client for a Simpler Objects
// bucket, reached through a locator (or an object server directly). All HTTP
// for the FUSE layer lives here so future write support (PUT with
// Expect: 100-continue) and auth (--api-key Bearer header, --ca-bundle TLS
// roots; see simpler-objects issue #37 / PR #84) land in one place.
package soclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound reports a 404 for a key or the bucket itself.
var ErrNotFound = errors.New("not found")

// ErrUnavailable reports a 503 that persisted through retries (an object
// mid-PUT, or no clean replica reachable).
var ErrUnavailable = errors.New("temporarily unavailable")

// StatusError is any other non-success HTTP response.
type StatusError struct {
	Status int
	URL    string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d", e.URL, e.Status)
}

// ObjectInfo is one entry of a bucket listing (ListBucketResponse.objects).
type ObjectInfo struct {
	Directory   bool    `json:"directory"`
	Size        *int64  `json:"size"` // null for directories
	Checksum    *string `json:"checksum"`
	ContentType *string `json:"content-type"`
}

const (
	// The locator answers reads with a 307 to an object server; a PUT of the
	// same key can make a replica answer 503 + Retry-After. Retry a couple of
	// times with a capped delay, then surface ErrUnavailable (mapped to
	// EAGAIN by the FUSE layer).
	maxRetries    = 2
	maxRetryDelay = 2 * time.Second
)

// Client talks to one bucket. Safe for concurrent use.
type Client struct {
	base *url.URL // locator URL including the bucket, no trailing slash
	http *http.Client
}

// New builds a Client for a bucket URL such as
// "http://localhost:29164/mybucket".
func New(bucketURL string, timeout time.Duration) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(bucketURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("bucket URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("bucket URL %q: scheme must be http or https", bucketURL)
	}
	if strings.Trim(u.Path, "/") == "" {
		return nil, fmt.Errorf("bucket URL %q: must include a bucket, e.g. http://localhost:29164/mybucket", bucketURL)
	}
	return &Client{
		base: u,
		// The default transport follows the locator's 307 (preserving Range,
		// stripping Authorization cross-host — required by the signed-URL
		// auth scheme) and pools connections across FUSE threads.
		http: &http.Client{Timeout: timeout},
	}, nil
}

// ListBucket fetches the bucket listing: object name -> info.
func (c *Client) ListBucket(ctx context.Context) (map[string]ObjectInfo, error) {
	resp, err := c.do(ctx, c.base.String()+"/", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		Objects map[string]ObjectInfo `json:"objects"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("bucket listing: %w", err)
	}
	if body.Objects == nil {
		body.Objects = map[string]ObjectInfo{}
	}
	return body.Objects, nil
}

// ReadRange reads up to n bytes of key starting at offset off. A read past
// EOF returns (nil, nil): the server answers 416, which is not an error for
// a filesystem read.
func (c *Client) ReadRange(ctx context.Context, key string, off int64, n int) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	rangeHeader := fmt.Sprintf("bytes=%d-%d", off, off+int64(n)-1)
	resp, err := c.do(ctx, c.objectURL(key), map[string]string{"Range": rangeHeader})
	if err != nil {
		if errors.Is(err, errRangeNotSatisfiable) {
			return nil, nil
		}
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		return io.ReadAll(io.LimitReader(resp.Body, int64(n)))
	case http.StatusOK:
		// Server ignored Range and sent the whole object: skip to the
		// offset and take just the window.
		if _, err := io.CopyN(io.Discard, resp.Body, off); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, nil
			}
			return nil, err
		}
		buf, err := io.ReadAll(io.LimitReader(resp.Body, int64(n)))
		if err != nil {
			return nil, err
		}
		return buf, nil
	default:
		// do() only returns 2xx, so this is unreachable; keep it defensive.
		return nil, &StatusError{Status: resp.StatusCode, URL: c.objectURL(key)}
	}
}

func (c *Client) objectURL(key string) string {
	return c.base.String() + "/" + url.PathEscape(key)
}

// errRangeNotSatisfiable is internal: ReadRange translates it to (nil, nil).
var errRangeNotSatisfiable = errors.New("range not satisfiable")

// do issues a GET and retries 503s per Retry-After. It returns only 2xx
// responses; everything else becomes a typed error.
func (c *Client) do(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return resp, nil
		case resp.StatusCode == http.StatusNotFound:
			resp.Body.Close()
			return nil, fmt.Errorf("%s: %w", rawURL, ErrNotFound)
		case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
			resp.Body.Close()
			return nil, errRangeNotSatisfiable
		case resp.StatusCode == http.StatusServiceUnavailable:
			delay := retryAfter(resp)
			resp.Body.Close()
			if attempt >= maxRetries {
				return nil, fmt.Errorf("%s: %w", rawURL, ErrUnavailable)
			}
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		default:
			status := resp.StatusCode
			resp.Body.Close()
			return nil, &StatusError{Status: status, URL: rawURL}
		}
	}
}

func retryAfter(resp *http.Response) time.Duration {
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
		if d := time.Duration(s) * time.Second; d < maxRetryDelay {
			return d
		}
	}
	return maxRetryDelay
}
