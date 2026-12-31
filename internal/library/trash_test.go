package library

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const fullArchive = "tiktok " + ttID + "\ntiktok 7000000000000000001\n"

func trashVideo(t *testing.T, target Target, video string, keep time.Duration) string {
	t.Helper()
	result, token, err := target.Trash([]string{video}, keep)
	if err != nil || result.Deleted != 1 || token == "" || exists(target.Path(video)) {
		t.Fatalf("Trash = %+v, %q, %v", result, token, err)
	}
	return token
}

func settle(t *testing.T, target Target) time.Time {
	t.Helper()
	next, err := target.SettleTrash()
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func checkRestored(t *testing.T, target Target, video string, previews []string) {
	t.Helper()
	for _, p := range append(previews, target.Path(video)) {
		if !exists(p) {
			t.Errorf("%s missing", p)
		}
	}
	if got := archive(t, target); got != fullArchive {
		t.Errorf("archive = %q", got)
	}
	if exists(filepath.Join(target.Dir(), trashDir)) {
		t.Error("trash folder left behind")
	}
}

func checkPurged(t *testing.T, target Target, video string, previews []string) {
	t.Helper()
	for _, p := range append(previews, target.Path(video), filepath.Join(target.Dir(), trashDir)) {
		if exists(p) {
			t.Errorf("%s left behind", p)
		}
	}
	if got := archive(t, target); got != "tiktok 7000000000000000001\n" {
		t.Errorf("archive = %q", got)
	}
}

func TestUndoRestoresEverything(t *testing.T) {
	target, video, _ := tiktokTarget(t)
	token := trashVideo(t, target, video, time.Minute)
	if _, err := ClaimUndo("*", "fast"); !errors.Is(err, ErrInvalidName) {
		t.Errorf("claim of a pattern = %v", err)
	}
	renamed, err := target.Rename("v")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := ClaimUndo(token, "fast")
	if err != nil || owner != renamed {
		t.Fatalf("ClaimUndo = %+v, %v", owner, err)
	}
	settle(t, owner)
	checkRestored(t, owner, video, owner.thumbPaths(video))
}

func TestUndoKeepsAFileThatASyncDownloadedAgain(t *testing.T) {
	target, video, previews := tiktokTarget(t)
	token := trashVideo(t, target, video, time.Minute)
	write(t, target.Path(video), "again")
	if _, err := ClaimUndo(token, "fast"); err != nil {
		t.Fatal(err)
	}
	settle(t, target)
	checkRestored(t, target, video, previews)
	if b, _ := os.ReadFile(target.Path(video)); string(b) != "again" {
		t.Errorf("content = %q", b)
	}
}

func TestExpiredDeleteIsFinal(t *testing.T) {
	target, video, previews := tiktokTarget(t)
	token := trashVideo(t, target, video, 0)
	settle(t, target)
	checkPurged(t, target, video, previews)
	if _, err := ClaimUndo(token, "fast"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("undo after the purge = %v", err)
	}
}

// A restart runs SettleTrash on every account that TrashAccounts lists.
func TestRestartSettlesEveryState(t *testing.T) {
	restart := func(t *testing.T, target Target) time.Time {
		t.Helper()
		if got := TrashAccounts("fast"); len(got) != 1 || got[0] != target {
			t.Fatalf("TrashAccounts = %+v", got)
		}
		return settle(t, target)
	}
	t.Run("inside the window the undo still works", func(t *testing.T) {
		target, video, previews := tiktokTarget(t)
		token := trashVideo(t, target, video, time.Minute)
		if next := restart(t, target); time.Until(next) < 50*time.Second {
			t.Errorf("next = %v", next)
		}
		if _, err := ClaimUndo(token, "fast"); err != nil {
			t.Fatal(err)
		}
		settle(t, target)
		checkRestored(t, target, video, previews)
	})
	t.Run("after the window the delete is finished", func(t *testing.T) {
		target, video, previews := tiktokTarget(t)
		trashVideo(t, target, video, 0)
		restart(t, target)
		checkPurged(t, target, video, previews)
	})
	t.Run("a claimed undo is finished", func(t *testing.T) {
		target, video, previews := tiktokTarget(t)
		if _, err := ClaimUndo(trashVideo(t, target, video, 0), "fast"); err != nil {
			t.Fatal(err)
		}
		restart(t, target)
		checkRestored(t, target, video, previews)
	})
	t.Run("a half-done delete is rolled back", func(t *testing.T) {
		target, video, previews := tiktokTarget(t)
		batch := target.batchPath(undoPrefix + "X")
		write(t, filepath.Join(batch, video), "x")
		if err := os.Remove(target.Path(video)); err != nil {
			t.Fatal(err)
		}
		restart(t, target)
		checkRestored(t, target, video, previews)
	})
	t.Run("a half-done purge is finished", func(t *testing.T) {
		target, video, previews := tiktokTarget(t)
		token := trashVideo(t, target, video, time.Minute)
		if err := os.Rename(target.batchPath(token), target.batchPath(purgePrefix+"X")); err != nil {
			t.Fatal(err)
		}
		restart(t, target)
		checkPurged(t, target, video, previews)
	})
}
