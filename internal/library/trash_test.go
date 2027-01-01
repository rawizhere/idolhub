package library

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const batchX = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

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
	done, err := target.SettleTrash()
	if err != nil {
		t.Fatal(err)
	}
	return done.Next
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
	aside, _ := filepath.Glob(filepath.Join(Root, duplicatesDir, "tiktok", "u", "*", video))
	if len(aside) != 1 {
		t.Fatalf("deleted copy not set aside: %v", aside)
	}
	if b, _ := os.ReadFile(aside[0]); string(b) != "x" {
		t.Errorf("set aside content = %q", b)
	}
}

func TestSecondDeleteDuringTheWindowKeepsTheUndoComplete(t *testing.T) {
	target, video, previews := tiktokTarget(t)
	token := trashVideo(t, target, video, time.Minute)
	if result, second, err := target.Trash([]string{video}, time.Minute); err != nil || result.Absent != 1 || second != "" {
		t.Fatalf("second Trash = %+v, %q, %v", result, second, err)
	}
	if _, err := ClaimUndo(token, "fast"); err != nil {
		t.Fatal(err)
	}
	settle(t, target)
	checkRestored(t, target, video, previews)
}

func TestSettleLeavesUnknownTrashEntriesAlone(t *testing.T) {
	target, _, _ := tiktokTarget(t)
	trash := filepath.Join(target.Dir(), trashDir)
	outside := filepath.Join(t.TempDir(), "outside.mp4")
	write(t, outside, "x")
	write(t, filepath.Join(trash, "mine", "keep.mp4"), "x")
	link := filepath.Join(trash, undoPrefix+batchX)
	if err := os.Symlink(filepath.Dir(outside), link); err != nil {
		t.Fatal(err)
	}
	settle(t, target)
	if !exists(outside) || !exists(filepath.Join(trash, "mine", "keep.mp4")) || !exists(link) {
		t.Error("settle touched an entry it does not own")
	}

	if err := os.RemoveAll(trash); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	hidden := filepath.Join(elsewhere, undoPrefix+batchX, "hidden.mp4")
	write(t, hidden, "x")
	if err := os.Symlink(elsewhere, trash); err != nil {
		t.Fatal(err)
	}
	if _, err := target.SettleTrash(); err == nil || !exists(hidden) || len(TrashAccounts("fast")) != 0 {
		t.Errorf("a symlinked trash folder was used, err = %v", err)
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
		batch := target.batchPath(undoPrefix + batchX)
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
		if err := os.Rename(target.batchPath(token), target.batchPath(purgePrefix+batchX)); err != nil {
			t.Fatal(err)
		}
		restart(t, target)
		checkPurged(t, target, video, previews)
	})
}

func TestMissingDiskKeepsTheTrash(t *testing.T) {
	target, video, previews := tiktokTarget(t)
	write(t, filepath.Join(Root, diskMarker), "")
	MarkerExpected.Store(true)
	t.Cleanup(func() { MarkerExpected.Store(false) })
	token := trashVideo(t, target, video, 0)
	if err := os.Rename(Root, "elsewhere"); err != nil {
		t.Fatal(err)
	}
	// A leftover under the mount point looks like the same account.
	write(t, target.batchPath(token)+"/"+video, "leftover")
	if _, err := target.SettleTrash(); !errors.Is(err, ErrUnavailable) || !exists(filepath.Join(target.batchPath(token), video)) {
		t.Errorf("settle without the disk = %v", err)
	}
	if err := os.RemoveAll(Root); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimUndo(token, "fast"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("claim without the disk = %v", err)
	}
	if _, err := target.SettleTrash(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("settle of an empty mount point = %v", err)
	}
	if result, _, err := target.Trash([]string{video}, time.Minute); !errors.Is(err, ErrUnavailable) || result.Absent != 0 {
		t.Errorf("delete without the disk = %+v, %v", result, err)
	}
	if !exists(previews[0]) {
		t.Error("the fast preview was removed without the disk")
	}
	if err := os.Rename("elsewhere", Root); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimUndo(token, "fast"); err != nil {
		t.Fatal(err)
	}
	settle(t, target)
	checkRestored(t, target, video, previews)
}

func TestClearNeverTakesAClaimedUndo(t *testing.T) {
	target, video, _ := tiktokTarget(t)
	token := trashVideo(t, target, video, time.Minute)
	if err := target.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimUndo(token, "fast"); !errors.Is(err, fs.ErrNotExist) || target.HasTrash() {
		t.Errorf("undo after the clear = %v", err)
	}

	write(t, target.Path(video), "x")
	write(t, target.Path("other.mp4"), "x")
	if _, err := ClaimUndo(trashVideo(t, target, video, time.Minute), "fast"); err != nil {
		t.Fatal(err)
	}
	if err := target.Clear(); err != nil {
		t.Fatal(err)
	}
	settle(t, target)
	if names := target.Names(); len(names) != 1 || names[0] != video {
		t.Errorf("files after the clear = %v, want the undone one", names)
	}
}

func TestUndoNeverOverwritesAfterADiskError(t *testing.T) {
	target, video, _ := tiktokTarget(t)
	if _, err := ClaimUndo(trashVideo(t, target, video, time.Minute), "fast"); err != nil {
		t.Fatal(err)
	}
	write(t, target.Path(video), "again")
	t.Cleanup(func() { lstat = os.Lstat })
	for _, failing := range []string{target.Dir(), filepath.Join(Root, duplicatesDir)} {
		lstat = func(path string) (fs.FileInfo, error) {
			if strings.HasPrefix(path, failing) {
				return nil, syscall.EIO
			}
			return os.Lstat(path)
		}
		if _, err := target.SettleTrash(); !errors.Is(err, syscall.EIO) || !target.HasTrash() {
			t.Errorf("settle with %s failing = %v", failing, err)
		}
		if b, _ := os.ReadFile(target.Path(video)); string(b) != "again" {
			t.Fatalf("the new copy was overwritten: %q", b)
		}
	}
}
