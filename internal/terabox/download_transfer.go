package terabox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const readBufferSize = 256 * 1024

// Backoff between retries: retryBaseDelay doubled per failure, capped at maxBackoff.
// Variables so tests can shorten them.
var (
	retryBaseDelay = time.Second
	maxBackoff     = 30 * time.Second
)

// statusError is returned for unexpected HTTP status codes.
type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("unexpected HTTP status %d", e.code) }

// linkExpired reports whether the status suggests the download link is no longer valid.
func (e *statusError) linkExpired() bool {
	switch e.code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	}
	return false
}

// writeError wraps local I/O failures, which are not worth retrying.
type writeError struct{ err error }

func (e *writeError) Error() string { return fmt.Sprintf("failed to write local file: %v", e.err) }
func (e *writeError) Unwrap() error { return e.err }

var errStalled = errors.New("connection stalled")

// linkHolder shares one download link between all chunk workers of a file and
// refreshes it once when it appears to have expired.
type linkHolder struct {
	mu    sync.Mutex
	url   string
	gen   int
	fetch func() (string, error)
}

func (l *linkHolder) get() (string, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.url, l.gen
}

// refresh fetches a new link unless another worker already replaced the
// generation the caller saw.
func (l *linkHolder) refresh(seenGen int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gen != seenGen {
		return nil
	}
	url, err := l.fetch()
	if err != nil {
		return err
	}
	l.url = url
	l.gen++
	return nil
}

// chunkJob describes one byte range to download into file.
type chunkJob struct {
	index   int
	start   int64
	end     int64
	done    *atomic.Int64 // bytes of this range already on disk
	onWrite func(n int)   // progress callback, called after the bytes are written
}

// fetchChunk downloads the remaining part of a chunk, retrying with
// exponential backoff. The failure counter is reset whenever an attempt makes
// progress, so a long transfer over a flaky connection keeps going.
func (c *Client) fetchChunk(
	ctx context.Context,
	httpClient *http.Client,
	links *linkHolder,
	file *os.File,
	job chunkJob,
	opts *DownloadOptions,
) error {
	failures := 0
	for {
		offset := job.start + job.done.Load()
		if offset > job.end {
			return nil
		}

		url, gen := links.get()
		n, err := c.fetchRange(ctx, httpClient, url, file, offset, job, opts.StallTimeout)
		if err == nil {
			continue // loop re-checks the offset and returns
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var we *writeError
		if errors.As(err, &we) {
			return err
		}

		if n > 0 {
			failures = 0
		}
		failures++
		if failures > opts.Retries {
			return fmt.Errorf("chunk #%d: giving up after %d failed attempts: %w", job.index+1, failures, err)
		}

		var se *statusError
		if (errors.As(err, &se) && se.linkExpired()) || failures%3 == 0 {
			if rerr := links.refresh(gen); rerr != nil {
				err = fmt.Errorf("%w (refreshing link failed: %v)", err, rerr)
			}
		}

		backoff := min(retryBaseDelay<<(failures-1), maxBackoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// fetchRange performs one HTTP request for bytes [offset, job.end] and writes
// them to file. It returns the number of bytes written.
func (c *Client) fetchRange(
	ctx context.Context,
	httpClient *http.Client,
	url string,
	file *os.File,
	offset int64,
	job chunkJob,
	stallTimeout time.Duration,
) (int64, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Abort the request when no data arrives for stallTimeout.
	var stalled atomic.Bool
	watchdog := time.AfterFunc(stallTimeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer watchdog.Stop()
	wrapErr := func(err error) error {
		if stalled.Load() && ctx.Err() == nil {
			return fmt.Errorf("%w: no data for %s", errStalled, stallTimeout)
		}
		return err
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("error creating request: %w", err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, job.end))
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", baseUrl)
	req.Close = true
	for _, cookie := range c.cookies {
		req.AddCookie(cookie)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, wrapErr(err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		if cr := resp.Header.Get("Content-Range"); cr != "" &&
			!strings.HasPrefix(cr, fmt.Sprintf("bytes %d-", offset)) {
			return 0, fmt.Errorf("server returned wrong range %q for offset %d", cr, offset)
		}
	case http.StatusOK:
		// The server ignored the Range header and sends the whole file; that
		// is only usable when we want it from the beginning.
		if offset != 0 {
			return 0, fmt.Errorf("server does not support resuming (got 200 for a range request)")
		}
	default:
		return 0, &statusError{resp.StatusCode}
	}

	want := job.end - offset + 1
	body := io.LimitReader(resp.Body, want)
	buf := make([]byte, readBufferSize)
	var written int64
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			watchdog.Reset(stallTimeout)
			if _, werr := file.WriteAt(buf[:n], offset+written); werr != nil {
				return written, &writeError{werr}
			}
			written += int64(n)
			job.done.Add(int64(n))
			job.onWrite(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return written, wrapErr(rerr)
		}
	}
	if written < want {
		return written, fmt.Errorf("connection closed early: %w", io.ErrUnexpectedEOF)
	}
	return written, nil
}
