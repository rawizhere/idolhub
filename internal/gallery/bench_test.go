package gallery

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/library"
	"idolhub/internal/store"
)

// scanDelay is the production cost of one file on the CIFS mount: 2.38 s for 28,466 files.
const scanDelay = 84 * time.Microsecond

const benchAccounts = 13

var benchWords = strings.Fields("stage photo update dress concert fancam airport selfie rehearsal practice behind today birthday anniversary summer winter tokyo seoul performance backstage smile guitar vocal dance leader")

func benchCaption(r *rand.Rand) string {
	words := make([]string, 6+r.IntN(20))
	for i := range words {
		words[i] = benchWords[r.IntN(len(benchWords))]
		if r.IntN(4) == 0 {
			words[i] = fmt.Sprintf("%s%d", words[i], r.IntN(3000))
		}
	}
	return strings.Join(words, " ") + " #" + benchWords[r.IntN(len(benchWords))]
}

// newBenchLibrary creates production-sized accounts: 28,466 files at scale 1, 5,066 of them in the biggest one.
func newBenchLibrary(b *testing.B, scale int) (*store.Store, []Account) {
	b.Helper()
	b.Chdir(b.TempDir())
	st, err := store.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })
	tx, err := st.DB.Begin()
	if err != nil {
		b.Fatal(err)
	}
	exec := func(query string, args ...any) {
		if _, err := tx.Exec(query, args...); err != nil {
			b.Fatal(err)
		}
	}
	r := rand.New(rand.NewPCG(1, 2))
	var accounts []Account
	id := 0
	for a := range benchAccounts {
		acc := Account{"twitter", fmt.Sprintf("idol_%02d", a)}
		accounts = append(accounts, acc)
		exec(`INSERT INTO accounts (platform, username) VALUES (?, ?)`, acc.Platform, acc.Username)
		dir := filepath.Join(library.Root, acc.Platform, acc.Username)
		if err := os.MkdirAll(dir, 0755); err != nil {
			b.Fatal(err)
		}
		files := 1950 * scale
		if a == 0 {
			files = 5066 * scale
		}
		for range files {
			id++
			at := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(r.IntN(5*365*24*3600)) * time.Second)
			name := fmt.Sprintf("%s_%019d_1.jpg", at.Format("2006-01-02_15-04-05"), id)
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0644); err != nil {
				b.Fatal(err)
			}
			exec(`INSERT INTO posts (id, platform, username, external_id, posted_at, text) VALUES (?, ?, ?, ?, ?, ?)`,
				id, acc.Platform, acc.Username, fmt.Sprintf("%019d", id), at, benchCaption(r))
			exec(`INSERT INTO post_media (post_id, url, kind, file) VALUES (?, ?, 'photo', ?)`, id, fmt.Sprintf("https://pbs.twimg.com/media/%d", id), name)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	if err := config.LoadConfig(st); err != nil {
		b.Fatal(err)
	}
	return st, accounts
}

// BenchmarkGallery measures requests over loaded data, over expired data, and the first one after a restart.
func BenchmarkGallery(b *testing.B) {
	for _, scale := range []int{1, 10} {
		b.Run(fmt.Sprintf("%dx", scale), func(b *testing.B) {
			st, accounts := newBenchLibrary(b, scale)
			x := NewIndex(st.Posts)
			x.Load(context.Background())
			requests := []struct {
				name string
				run  func()
			}{
				{"recent", func() { x.Recent(accounts, 24) }},
				{"page", func() { _, _ = x.Files("twitter", "idol_00", Filter{}, 1) }},
				{"search-common", func() { x.Search(accounts, "stage") }},
				{"search-typo", func() { x.Search(accounts, "rehearal") }},
				{"search-two-words", func() { x.Search(accounts, "stage tokyo") }},
				{"storage", func() {
					x.Volume()
					for _, acc := range accounts {
						x.Usage(acc.Platform, acc.Username)
					}
				}},
			}
			for _, req := range requests {
				b.Run(req.name+"/warm", func(b *testing.B) {
					req.run()
					for b.Loop() {
						req.run()
					}
				})
			}

			ctx, stop := context.WithCancel(context.Background())
			var refresher sync.WaitGroup
			b.Cleanup(func() {
				stop()
				refresher.Wait()
			})
			x.scan = slowScan
			refresher.Go(func() {
				for ctx.Err() == nil {
					x.Refresh(ctx)
				}
			})
			for _, req := range requests {
				b.Run(req.name+"/expired", func(b *testing.B) {
					for b.Loop() {
						req.run()
					}
				})
			}
			b.Run("restart", func(b *testing.B) {
				for b.Loop() {
					y := NewIndex(st.Posts)
					y.Load(context.Background())
					y.Recent(accounts, 24)
				}
			})
		})
	}
}

// slowScan reads the folder at the speed of the production mount.
func slowScan(ctx context.Context, t library.Target) (library.Scan, error) {
	s, err := t.Scan(ctx)
	select {
	case <-ctx.Done():
	case <-time.After(time.Duration(len(s.Files)) * scanDelay):
	}
	return s, err
}
