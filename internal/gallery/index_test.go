package gallery

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/library"
	"idolhub/internal/store"
)

type fixture struct {
	*Index
	st *store.Store
	t  *testing.T
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	t.Chdir(t.TempDir())
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := config.LoadConfig(st); err != nil {
		t.Fatal(err)
	}
	x := NewIndex(st.Posts)
	x.Load(context.Background())
	if err := x.MarkDisk(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fixture{x, st, t}
}

func (f fixture) file(platform, username, name string) {
	f.t.Helper()
	path := filepath.Join(library.Root, platform, username, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		f.t.Fatal(err)
	}
	if err := f.Invalidate(platform, username); err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) post(username, id, date, text string, files ...string) {
	f.t.Helper()
	at, err := time.Parse("2006-01-02 15:04", date)
	if err != nil {
		f.t.Fatal(err)
	}
	p := store.Post{Platform: "twitter", Username: username, ExternalID: id, PostedAt: at, Text: text}
	for _, name := range files {
		p.Media = append(p.Media, store.PostMedia{URL: "https://cdn.example/" + name, Kind: "photo", File: name})
	}
	if err := f.st.Posts.UpsertPost(context.Background(), p); err != nil {
		f.t.Fatal(err)
	}
	if err := f.Invalidate("twitter", username); err != nil {
		f.t.Fatal(err)
	}
}

func names(files []File) []string {
	out := []string{}
	for _, f := range files {
		out = append(out, f.Filename)
	}
	return out
}

func TestRejectsNamesOutsideTheLibrary(t *testing.T) {
	x := newFixture(t)
	if err := os.WriteFile("secret.txt", []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Files("x", "../..", Filter{}, 1); !errors.Is(err, library.ErrInvalidName) {
		t.Errorf("Files error = %v, want ErrInvalidName", err)
	}
	if _, err := x.Meta("..", "x"); !errors.Is(err, library.ErrInvalidName) {
		t.Errorf("Meta error = %v, want ErrInvalidName", err)
	}
}

func TestFilesJoinPosts(t *testing.T) {
	x := newFixture(t)
	x.file("twitter", "idol", "2024-05-01_10-00-00_a.jpg")
	x.file("twitter", "idol", "2024-05-02_10-00-00_b.mp4")
	x.file("twitter", "idol", "2024-05-03_10-00-00_c.jpg.part")
	x.post("idol", "111", "2024-05-01 10:00", "Stage photos #Kwave https://t.co/abc", "2024-05-01_10-00-00_a.jpg", "gone.jpg")

	page, err := x.Files("twitter", "idol", Filter{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(page.Items), []string{"2024-05-02_10-00-00_b.mp4", "2024-05-01_10-00-00_a.jpg"}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	a := page.Items[1]
	if a.Caption != "Stage photos #Kwave" || a.SourceURL != "https://x.com/idol/status/111" || a.Date != "2024-05-01" {
		t.Errorf("file = %+v", a)
	}
	for name, f := range map[string]Filter{
		"type": {Type: "image"}, "tag": {Tags: []string{"#kwave"}}, "query": {Query: "stage"}, "typo": {Query: "photis"}, "words apart": {Query: "photos 2024-05-01"},
	} {
		page, err := x.Files("twitter", "idol", f, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].Filename != a.Filename {
			t.Errorf("%s filter: %v, %v", name, names(page.Items), err)
		}
	}
	posts, err := x.Posts("twitter", "idol", Filter{}, 1)
	if err != nil || len(posts.Items) != 1 || len(posts.Items[0].Files) != 1 {
		t.Errorf("posts = %+v, %v; want one post with the one file that exists", posts, err)
	}
}

func TestSearchNeedsEveryWord(t *testing.T) {
	x := newFixture(t)
	x.file("twitter", "idol", "2024-05-01_10-00-00_a.jpg")
	x.file("twitter", "idol", "2024-05-02_10-00-00_b.jpg")
	x.post("idol", "1", "2024-05-01 10:00", "red dress", "2024-05-01_10-00-00_a.jpg")
	x.post("idol", "2", "2024-05-02 10:00", "blue dress", "2024-05-02_10-00-00_b.jpg")
	accounts := []Account{{"twitter", "idol"}}

	for query, want := range map[string]int{"dress": 2, "red dress": 1, "idol blue": 1, "rad": 0, "green dress": 0, "d": 0, " ": 0} {
		if _, total := x.Search(accounts, query); total != want {
			t.Errorf("Search(%q) = %d files, want %d", query, total, want)
		}
	}
}

func TestPostsSortByTimeOfDay(t *testing.T) {
	x := newFixture(t)
	x.post("idol", "morning", "2024-05-01 08:00", "a")
	x.post("idol", "evening", "2024-05-01 20:00", "b")
	x.post("idol", "noon", "2024-05-01 12:00", "c")

	for _, tc := range []struct {
		f    Filter
		want []string
	}{
		{Filter{}, []string{"evening", "noon", "morning"}},
		{Filter{OldestFirst: true}, []string{"morning", "noon", "evening"}},
	} {
		page, err := x.Posts("twitter", "idol", tc.f, 1)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range page.Items {
			got = append(got, p.ID)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("order = %v, want %v", got, tc.want)
		}
	}
}

func TestPaginate(t *testing.T) {
	items := make([]int, pageSize+1)
	all := func(*int) bool { return true }
	show := func(i *int) int { return *i }
	if p := paginate(items, false, 1, all, show); len(p.Items) != pageSize || !p.More {
		t.Errorf("page 1 = %d items, more %v", len(p.Items), p.More)
	}
	if p := paginate(items, false, 2, all, show); len(p.Items) != 1 || p.More {
		t.Errorf("page 2 = %d items, more %v", len(p.Items), p.More)
	}
	if p := paginate(items, false, 1<<62, all, show); len(p.Items) != 0 || p.More {
		t.Errorf("huge page = %d items, more %v", len(p.Items), p.More)
	}
}

func TestUnicodeHashtags(t *testing.T) {
	x := newFixture(t)
	x.file("twitter", "idol", "2024-05-01_10-00-00_a.jpg")
	x.file("twitter", "idol", "2024-05-02_10-00-00_b.jpg")
	x.post("idol", "1", "2024-05-01 10:00", "무대 #카리나, #カリナ! #น้ำ #Été_2024", "2024-05-01_10-00-00_a.jpg")
	x.post("idol", "2", "2024-05-02 10:00", "#윈터", "2024-05-02_10-00-00_b.jpg")

	for _, tag := range []string{"#카리나", "#カリナ", "#น้ำ", " #ÉTÉ_2024 "} {
		page, err := x.Files("twitter", "idol", Filter{Tags: []string{tag}}, 1)
		if got := names(page.Items); err != nil || !slices.Equal(got, []string{"2024-05-01_10-00-00_a.jpg"}) {
			t.Errorf("tag %q: files = %v, %v", tag, got, err)
		}
		posts, err := x.Posts("twitter", "idol", Filter{Tags: []string{tag}}, 1)
		if err != nil || len(posts.Items) != 1 || posts.Items[0].ID != "1" {
			t.Errorf("tag %q: posts = %+v, %v", tag, posts.Items, err)
		}
	}
	meta, err := x.Meta("twitter", "idol")
	if err != nil || len(meta.Hashtags) != 5 {
		t.Errorf("hashtags = %v, %v; want 5", meta.Hashtags, err)
	}
}

func TestFilesSortUndatedLast(t *testing.T) {
	x := newFixture(t)
	want := []string{"2024-05-02_10-00-00_b.jpg", "2024-05-02_09-00-00_a.jpg", "2024-05-01_10-00-00_c.jpg", "zzz.jpg", "2024-13-45_bad.jpg"}
	for _, name := range want {
		x.file("twitter", "idol", name)
	}
	page, err := x.Files("twitter", "idol", Filter{}, 1)
	if got := names(page.Items); err != nil || !slices.Equal(got, want) {
		t.Errorf("order = %v, %v; want %v", got, err, want)
	}
}

func TestPaginateOldestFirst(t *testing.T) {
	items := make([]int, 2*pageSize+4)
	for i := range items {
		items[i] = i
	}
	even := func(i *int) bool { return *i%2 == 0 }
	show := func(i *int) int { return *i }
	p := paginate(items, true, 1, even, show)
	if len(p.Items) != pageSize || p.Items[0] != 2*pageSize+2 || !p.More {
		t.Errorf("page 1 = %v, more %v", p.Items, p.More)
	}
	if p = paginate(items, true, 2, even, show); !slices.Equal(p.Items, []int{2, 0}) || p.More {
		t.Errorf("page 2 = %v, more %v", p.Items, p.More)
	}
}

func TestSearchMatchesOldSearch(t *testing.T) {
	x := newFixture(t)
	r := rand.New(rand.NewPCG(3, 4))
	words := strings.Fields("stage photo update dress Concert fancam rehearsal birthday 카리나 無題 idol 2024 jpg #kwave été")
	word := func() string { return words[r.IntN(len(words))] }
	accounts := []Account{{"twitter", "idol"}, {"twitter", "Other"}, {"twitter", "third"}}
	for _, acc := range accounts {
		var files []library.File
		var rows []store.Post
		for i := range 150 {
			// Few distinct times, so accounts share names and ties happen.
			name := fmt.Sprintf("2024-%02d-%02d_10-00-00_%d.jpg", 1+r.IntN(3), 1+r.IntN(5), i)
			if i%20 == 0 {
				name = fmt.Sprintf("undated%d.jpg", i)
			}
			files = append(files, library.File{Name: name, Size: int64(i)})
			rows = append(rows, store.Post{ExternalID: fmt.Sprint(i), Text: word() + " " + word() + " " + word(), Media: []store.PostMedia{{File: name}}})
		}
		x.snaps[keyOf(acc.Platform, acc.Username)] = newSnapshot(library.Target{Platform: acc.Platform, Username: acc.Username}, files, rows)
	}

	var long []string
	for i := range maxCachedWords + 100 {
		long = append(long, fmt.Sprintf("word%dend", i))
	}
	longFile := library.File{Name: "2024-04-01_10-00-00_long.jpg"}
	accounts = append(accounts, Account{"twitter", "long"})
	x.snaps[keyOf("twitter", "long")] = newSnapshot(library.Target{Platform: "twitter", Username: "long"}, []library.File{longFile},
		[]store.Post{{ExternalID: "1", Text: strings.Join(long, " "), Media: []store.PostMedia{{File: longFile.Name}}}})

	old := oldFiles(x.Index, accounts)
	for _, last := range []string{"", " wrd599end", " missing"} {
		query := strings.Join(long, " ") + last
		got, total := x.Search(accounts, query)
		if want, wantTotal := oldSearch(old, query); total != wantTotal || !reflect.DeepEqual(got, want) {
			t.Errorf("long query ending in %q = %d files, want %d", last, total, wantTotal)
		}
	}
	overLimit := 0
	for range 10000 {
		var parts []string
		for range 1 + r.IntN(2) {
			w := []rune(word())
			switch r.IntN(4) {
			case 0:
				w[r.IntN(len(w))] = 'x'
			case 1:
				w = w[:1+r.IntN(len(w))]
			}
			parts = append(parts, string(w))
			if r.IntN(4) == 0 {
				parts = append(parts, parts[0])
			}
		}
		query := strings.Join(parts, " ")
		got, total := x.Search(accounts, query)
		want, wantTotal := oldSearch(old, query)
		if total != wantTotal || !reflect.DeepEqual(got, want) {
			t.Fatalf("Search(%q) = %d files, want %d in the old order", query, total, wantTotal)
		}
		if total > searchLimit {
			overLimit++
		}
	}
	if overLimit == 0 {
		t.Error("no query went over the limit")
	}
}

func TestUnavailableDiskKeepsTheLibrary(t *testing.T) {
	x := newFixture(t)
	accounts := []Account{{"twitter", "idol"}, {"twitter", "other"}, {"tiktok", "third"}}
	for _, acc := range accounts {
		x.file(acc.Platform, acc.Username, "2024-05-01_10-00-00_a.jpg")
	}
	x.post("idol", "1", "2024-05-01 10:00", "stage", "2024-05-01_10-00-00_a.jpg")
	want := x.Recent(accounts, 24)

	check := func(when string, y *Index) {
		t.Helper()
		if got := y.Recent(accounts, 24); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: recent = %v, want %v", when, names(got), names(want))
		}
	}
	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	move(library.Root, "elsewhere")
	x.Refresh(context.Background())
	check("no media folder", x.Index)
	if err := os.Mkdir(library.Root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := x.Invalidate("twitter", "idol"); !errors.Is(err, library.ErrUnavailable) {
		t.Errorf("Invalidate on an empty mount point = %v, want ErrUnavailable", err)
	}
	check("empty mount point", x.Index)

	restarted := NewIndex(x.st.Posts)
	restarted.Load(context.Background())
	check("restart", restarted)
	restarted.Refresh(context.Background())
	check("refresh after a restart", restarted)

	if err := os.Remove(library.Root); err != nil {
		t.Fatal(err)
	}
	move("elsewhere", library.Root)
	move(filepath.Join(library.Root, ".idolhub"), "marker")
	if err := x.Invalidate("twitter", "idol"); !errors.Is(err, library.ErrUnavailable) {
		t.Errorf("media without the marker = %v, want ErrUnavailable", err)
	}
	move("marker", filepath.Join(library.Root, ".idolhub"))
	for _, acc := range accounts {
		if err := os.RemoveAll(filepath.Join(library.Root, acc.Platform, acc.Username)); err != nil {
			t.Fatal(err)
		}
	}
	x.Refresh(context.Background())
	if got := x.Recent(accounts, 24); len(got) != 0 {
		t.Errorf("folders deleted outside the app still show %v", names(got))
	}
}

func TestFirstMarkNeedsAKnownFile(t *testing.T) {
	x := newFixture(t)
	x.post("idol", "1", "2024-05-01 10:00", "stage", "2024-05-01_10-00-00_a.jpg")
	if _, err := x.st.DB.Exec(`DELETE FROM settings`); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(library.Root, ".idolhub")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		dir := filepath.Join(library.Root, "twitter", "idol")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("2020-01-01_10-00-00_leftover.jpg")
	if err := x.MarkDisk(context.Background()); !errors.Is(err, library.ErrUnavailable) {
		t.Errorf("a wrong folder = %v, want ErrUnavailable", err)
	}
	if recorded, err := x.st.Posts.MediaMarkerRecorded(context.Background()); recorded || err != nil {
		t.Errorf("a wrong folder was recorded: %v, %v", recorded, err)
	}
	write("2024-05-01_10-00-00_a.jpg")
	if err := x.MarkDisk(context.Background()); err != nil {
		t.Errorf("the mounted library: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error(err)
	}
}

func TestRefreshDuringARenameLosesNoFiles(t *testing.T) {
	x := newFixture(t)
	x.file("twitter", "idol", "2024-05-01_10-00-00_a.jpg")
	x.post("idol", "1", "2024-05-01 10:00", "stage", "2024-05-01_10-00-00_a.jpg")
	target, err := library.Open("twitter", "idol", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.Rename("star"); err != nil {
		t.Fatal(err)
	}
	x.Refresh(context.Background())
	if err := x.st.Accounts.Rename(context.Background(), "twitter", "idol", "star"); err != nil {
		t.Fatal(err)
	}
	x.Renamed("twitter", "idol", "star")
	if got := x.Recent([]Account{{"twitter", "star"}}, 24); len(got) != 1 || got[0].Caption != "stage" {
		t.Errorf("after the rename: %+v, want the file with its post", got)
	}
	if x.get("twitter", "idol") != nil {
		t.Error("the old name still has a view")
	}
}

func TestOwnChangesBeatARunningRefresh(t *testing.T) {
	x := newFixture(t)
	accounts := []Account{{"twitter", "idol"}}
	x.file("twitter", "idol", "2024-05-01_10-00-00_a.jpg")
	target, err := library.Open("twitter", "idol", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func()
		want   []string
	}{
		{"sync", func() { x.file("twitter", "idol", "2024-05-02_10-00-00_b.jpg") }, []string{"2024-05-02_10-00-00_b.jpg", "2024-05-01_10-00-00_a.jpg"}},
		{"delete", func() {
			r, _, err := target.Trash([]string{"2024-05-01_10-00-00_a.jpg"}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			x.Removed("twitter", "idol", r)
		}, []string{"2024-05-02_10-00-00_b.jpg"}},
		{"clear", func() {
			if err := target.Clear(); err != nil {
				t.Fatal(err)
			}
			x.Cleared("twitter", "idol")
		}, []string{}},
	} {
		scanned, release := make(chan struct{}), make(chan struct{})
		var started atomic.Bool
		x.scan = func(ctx context.Context, target library.Target) (library.Scan, error) {
			s, err := target.Scan(ctx)
			if started.CompareAndSwap(false, true) {
				close(scanned)
				<-release
			}
			return s, err
		}
		var refresh sync.WaitGroup
		refresh.Go(func() { x.Refresh(context.Background()) })
		<-scanned
		// Deadlocks when a change waits for the running scan.
		tc.change()
		if got := names(x.Recent(accounts, 24)); !slices.Equal(got, tc.want) {
			t.Errorf("after %s: files = %v, want %v", tc.name, got, tc.want)
		}
		close(release)
		refresh.Wait()
		if got := names(x.Recent(accounts, 24)); !slices.Equal(got, tc.want) {
			t.Errorf("after %s: the older scan won, files = %v, want %v", tc.name, got, tc.want)
		}
	}
}
