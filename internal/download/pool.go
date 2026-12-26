package download

import (
	"context"
	"fmt"
	"time"

	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/disintegration/imaging"
	_ "golang.org/x/image/webp"
)

// Result is the outcome of one pool job.
type Result int

const (
	Skipped Result = iota
	Downloaded
	// Failed marks a retryable failure: the sync must not advance its watermark past it.
	Failed
)

// Counts tallies pool job outcomes.
type Counts struct {
	Downloaded, Skipped, Failed int32
}

// Pool runs fn over jobs across numWorkers goroutines and tallies results.
type Pool struct {
	wg sync.WaitGroup
	d  atomic.Int32
	s  atomic.Int32
	f  atomic.Int32
}

// Start launches workers right away; close jobs, then call Wait.
func Start[T any](ctx context.Context, jobs <-chan T, numWorkers int, fn func(ctx context.Context, item T) Result) *Pool {
	p := &Pool{}
	for range numWorkers {
		p.wg.Go(func() {
			for item := range jobs {
				if ctx.Err() != nil {
					// keep draining so producers never block on a full channel
					p.f.Add(1)
					continue
				}
				switch fn(ctx, item) {
				case Downloaded:
					p.d.Add(1)
				case Failed:
					p.f.Add(1)
				default:
					p.s.Add(1)
				}
			}
		})
	}
	return p
}

// Wait blocks until all workers finish and returns the tallies.
func (p *Pool) Wait() Counts {
	p.wg.Wait()
	return Counts{Downloaded: p.d.Load(), Skipped: p.s.Load(), Failed: p.f.Load()}
}

// IsVideo reports whether a file name has a video extension.
func IsVideo(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".mov", ".m4v", ".webm":
		return true
	}
	return false
}

func GenerateThumbnail(srcPath, dstPath string) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create thumbnail directory: %w", err)
	}

	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	return RenderThumbnail(context.Background(), src, dstPath)
}

// RenderThumbnail reads an already opened media file. The caller owns the destination.
func RenderThumbnail(ctx context.Context, src *os.File, dstPath string) error {
	if IsVideo(src.Name()) {
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-ss", "00:00:00.100", "-i", "/dev/fd/3", "-frames:v", "1", "-vf", "scale=480:-2", "-q:v", "3", "-update", "1", dstPath)
		cmd.ExtraFiles = []*os.File{src}
		return cmd.Run()
	}
	img, err := imaging.Decode(src, imaging.AutoOrientation(true))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return imaging.Save(imaging.Fit(img, 480, 480, imaging.Lanczos), dstPath, imaging.JPEGQuality(80))
}
