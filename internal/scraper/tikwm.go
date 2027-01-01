package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"idolhub/internal/browser"
	"idolhub/internal/download"
	"idolhub/internal/library"
)

var (
	// errOriginalMissing means tikwm answered but has no usable file for this video.
	errOriginalMissing = errors.New("no original")
	// errTikwmLimit means the request quota of this host is used up.
	errTikwmLimit = errors.New("tikwm request limit reached")
)

var (
	tikwmURL = "https://www.tikwm.com"
	// tikwmLimiter covers every API request of the process, because the quota is counted per IP address.
	tikwmLimiter = rate.NewLimiter(rate.Every(time.Second), 1)
	tikwmPause   = 5 * time.Second
)

const (
	tikwmTries = 3
	tikwmPolls = 30
	tikwmReady = 2
)

// tikwm finds the original uploads of TikTok videos. It gets only the public link of a video, never cookies.
type tikwm struct {
	api, files *http.Client
	// remaining is the quota left today, -1 while unknown.
	remaining atomic.Int64
}

type tikwmFile struct {
	URL      string  `json:"play_url"`
	Size     int64   `json:"size"`
	Duration float64 `json:"duration"`
}

func newTikwm() *tikwm {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 45 * time.Second
	c := &tikwm{
		api:   &http.Client{Transport: transport, Timeout: 45 * time.Second},
		files: &http.Client{Transport: transport, Timeout: 20 * time.Minute},
	}
	c.remaining.Store(-1)
	return c
}

func (c *tikwm) close() { c.files.CloseIdleConnections() }

// find asks for the original of a video and waits until its link is ready.
func (c *tikwm) find(ctx context.Context, username, id string) (tikwmFile, error) {
	form := url.Values{"url": {tiktokVideoURL(username, id)}, "web": {"1"}}
	var task struct {
		ID string `json:"task_id"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/video/task/submit", form, &task); err != nil {
		return tikwmFile{}, err
	}
	if task.ID == "" {
		return tikwmFile{}, fmt.Errorf("%w: tikwm returned no task", errOriginalMissing)
	}
	for range tikwmPolls {
		var result struct {
			Status int       `json:"status"`
			Detail tikwmFile `json:"detail"`
		}
		if err := c.call(ctx, http.MethodGet, "/api/video/task/result?task_id="+url.QueryEscape(task.ID), nil, &result); err != nil {
			return tikwmFile{}, err
		}
		switch {
		case result.Status == tikwmReady && strings.HasPrefix(result.Detail.URL, "https://"):
			return result.Detail, nil
		case result.Status >= tikwmReady:
			return tikwmFile{}, fmt.Errorf("%w: tikwm task ended with status %d", errOriginalMissing, result.Status)
		}
	}
	return tikwmFile{}, fmt.Errorf("%w: tikwm task is not ready in time", errOriginalMissing)
}

func (c *tikwm) call(ctx context.Context, method, path string, form url.Values, out any) error {
	var err error
	for try := range tikwmTries {
		if try > 0 {
			if serr := sleep(ctx, tikwmPause); serr != nil {
				return serr
			}
		}
		var again bool
		if again, err = c.callOnce(ctx, method, path, form, out); err == nil || !again || ctx.Err() != nil {
			break
		}
	}
	return err
}

func (c *tikwm) callOnce(ctx context.Context, method, path string, form url.Values, out any) (again bool, err error) {
	if err := tikwmLimiter.Wait(ctx); err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, method, tikwmURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", browser.UA)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.api.Do(req)
	if err != nil {
		return true, fmt.Errorf("tikwm: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if n, err := strconv.ParseInt(resp.Header.Get("X-Limit-Request-Remaining"), 10, 64); err == nil {
		c.remaining.Store(n)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return true, errTikwmLimit
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode >= 500, fmt.Errorf("tikwm: %w", download.StatusError(resp.StatusCode))
	}
	var body struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return true, fmt.Errorf("tikwm: read the answer: %w", err)
	}
	if body.Code != 0 {
		msg := strings.ToLower(body.Msg)
		if strings.Contains(msg, "limit") {
			return true, fmt.Errorf("%w: %s", errTikwmLimit, body.Msg)
		}
		return strings.Contains(msg, "try again"), fmt.Errorf("%w: tikwm: %s", errOriginalMissing, body.Msg)
	}
	if err := json.Unmarshal(body.Data, out); err != nil {
		return false, fmt.Errorf("tikwm: read the answer: %w", err)
	}
	return false, nil
}

// fetch downloads the file to dir and checks that it is whole.
func (c *tikwm) fetch(ctx context.Context, file tikwmFile, dir string) (path string, info videoInfo, err error) {
	path = filepath.Join(dir, "original.mp4")
	if _, err := download.File(ctx, c.files, file.URL, path, download.FileOpts{Header: http.Header{"User-Agent": {browser.UA}}}); err != nil {
		return "", info, fmt.Errorf("download the original: %w", err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		return "", info, err
	}
	if file.Size > 0 && stat.Size() != file.Size {
		return "", info, fmt.Errorf("%w: got %d of %d bytes", errOriginalMissing, stat.Size(), file.Size)
	}
	if err := download.CheckComplete(path); err != nil {
		return "", info, fmt.Errorf("%w: %w", errOriginalMissing, err)
	}
	if info, err = probeVideo(ctx, path); err != nil {
		return "", info, fmt.Errorf("%w: %w", errOriginalMissing, err)
	}
	// tikwm reports whole seconds
	if file.Duration > 0 && math.Abs(info.Duration-file.Duration) > 2 {
		return "", info, fmt.Errorf("%w: it lasts %.1f s instead of %.0f s", errOriginalMissing, info.Duration, file.Duration)
	}
	return path, info, nil
}

// saveNew downloads a video that the account does not have yet.
func (c *tikwm) saveNew(ctx context.Context, files library.Target, id string) error {
	file, err := c.find(ctx, files.Username, id)
	if err != nil {
		return err
	}
	dir, err := files.TempDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path, info, err := c.fetch(ctx, file, dir)
	if err != nil {
		return err
	}
	if !info.Audio {
		return fmt.Errorf("%w: the file has no sound", errOriginalMissing)
	}
	return files.Add(path, ttCanonicalName(id, "mp4"))
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
