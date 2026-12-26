package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// File downloads url to dstPath unless the file already exists (unless o.Force is set).
func File(ctx context.Context, client *http.Client, rawURL, dstPath string, o FileOpts) (bool, error) {
	if !o.Force {
		if _, err := os.Stat(dstPath); err == nil {
			return false, nil
		}
	}
	if o.Jitter > 0 {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(time.Duration(rand.Int64N(int64(o.Jitter)))):
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, err
	}
	req.Header = o.Header

	var resp *http.Response
	var lastErr error
	for attempt := 0; attempt < 3 && resp == nil; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(time.Duration(1<<(attempt-1)) * time.Second):
			}
		}
		r, doErr := client.Do(req)
		if doErr != nil {
			lastErr = doErr
			continue
		}
		if r.StatusCode != http.StatusOK {
			_ = r.Body.Close()
			lastErr = StatusError(r.StatusCode)
			if !isRetryable(lastErr) {
				return false, lastErr
			}
			continue
		}
		resp = r
	}
	if resp == nil {
		return false, lastErr
	}
	defer func() { _ = resp.Body.Close() }()

	// Write to a temp file and rename: a partial file at dstPath would pass the exists check above forever.
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), "."+filepath.Base(dstPath)+".part-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, resp.Body); err != nil {
		return false, err
	}
	if resp.ContentLength >= 0 {
		if info, err := tmp.Stat(); err == nil && info.Size() != resp.ContentLength {
			return false, fmt.Errorf("short body: got %d of %d bytes", info.Size(), resp.ContentLength)
		}
	}
	var head [512]byte
	n, err := tmp.ReadAt(head[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if n == 0 || strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") || strings.HasPrefix(http.DetectContentType(bytes.TrimPrefix(head[:n], []byte{0xef, 0xbb, 0xbf})), "text/html") {
		return false, fmt.Errorf("%w: empty or HTML response", ErrIncomplete)
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Chmod(tmpPath, 0644); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return false, err
	}
	committed = true
	return true, nil
}

type FileOpts struct {
	Header http.Header
	Jitter time.Duration
	Force  bool
}

// isRetryable allows retries only for network errors and 5xx responses.
func isRetryable(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.code >= 500
	}
	return true
}
