package gallery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
	return fixture{NewIndex(st.Posts), st, t}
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
	all := func(int) bool { return true }
	if p := paginate(items, false, 1, all); len(p.Items) != pageSize || !p.More {
		t.Errorf("page 1 = %d items, more %v", len(p.Items), p.More)
	}
	if p := paginate(items, false, 2, all); len(p.Items) != 1 || p.More {
		t.Errorf("page 2 = %d items, more %v", len(p.Items), p.More)
	}
	if p := paginate(items, false, 1<<62, all); len(p.Items) != 0 || p.More {
		t.Errorf("huge page = %d items, more %v", len(p.Items), p.More)
	}
}

func TestInvalidateShowsNewFiles(t *testing.T) {
	x := newFixture(t)
	x.file("twitter", "idol", "2024-05-01_10-00-00_a.jpg")
	if n := x.Count("twitter", "idol"); n != 1 {
		t.Fatalf("Count = %d, want 1", n)
	}
	x.file("twitter", "idol", "2024-05-02_10-00-00_b.jpg")
	x.Invalidate("twitter", "idol")
	if n := x.Count("twitter", "idol"); n != 2 {
		t.Errorf("Count after Invalidate = %d, want 2", n)
	}
}

func TestCacheDropDuringLoad(t *testing.T) {
	var c cache[int]
	c.get("a", func() (int, error) {
		c.drop("a")
		return 1, nil
	})
	if v := c.get("a", func() (int, error) { return 2, nil }); v != 2 {
		t.Errorf("get = %d, want a fresh load", v)
	}
}

func TestDropIgnoresCase(t *testing.T) {
	var c cache[int]
	load := func(v int) func() (int, error) { return func() (int, error) { return v, nil } }
	c.get("x/Idol", load(1))
	c.drop("x/idol")
	if got := c.get("x/Idol", load(2)); got != 2 {
		t.Errorf("got %d, want the reloaded value", got)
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
	even := func(i int) bool { return i%2 == 0 }
	p := paginate(items, true, 1, even)
	if len(p.Items) != pageSize || p.Items[0] != 2*pageSize+2 || !p.More {
		t.Errorf("page 1 = %v, more %v", p.Items, p.More)
	}
	if p = paginate(items, true, 2, even); !slices.Equal(p.Items, []int{2, 0}) || p.More {
		t.Errorf("page 2 = %v, more %v", p.Items, p.More)
	}
}

func TestCacheKeyIgnoresCase(t *testing.T) {
	var c cache[int]
	load := func(v int) func() (int, error) { return func() (int, error) { return v, nil } }
	c.get("x/Idol", load(1))
	if got := c.get("X/idol", load(2)); got != 1 {
		t.Errorf("got %d, want the cached value", got)
	}
	c.drop("x/IDOL")
	if got := c.get("x/idol", load(3)); got != 3 {
		t.Errorf("got %d, want the reloaded value", got)
	}
}

func TestMissingFolderIsNotCached(t *testing.T) {
	x := newFixture(t)
	if n := x.Count("twitter", "idol"); n != 0 {
		t.Fatalf("Count = %d, want 0", n)
	}
	x.file("twitter", "idol", "2024-05-01_10-00-00_a.jpg")
	if n := x.Count("twitter", "idol"); n != 1 {
		t.Errorf("Count = %d, want 1 without an Invalidate", n)
	}
}
