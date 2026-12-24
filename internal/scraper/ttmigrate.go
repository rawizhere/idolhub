package scraper

import (
	"log/slog"
	"os"
	"strconv"
	"time"

	"idolhub/internal/library"
)

// MigrateTikTokNames renames every video of every account to the canonical <date>_<id> name and returns the accounts
// whose files changed, for the gallery cache. Safe to run on every start.
func MigrateTikTokNames(thumbsDir string) []string {
	var changed []string
	for _, t := range library.Accounts("tiktok", thumbsDir) {
		if err := t.SyncArchive(false); err != nil {
			slog.Warn("Failed to update the download archive", "user", t.Username, "platform", t.Platform, "error", err)
		}
		if n := NormalizeTikTokNames(t); n > 0 {
			changed = append(changed, t.Username)
			slog.Info("TikTok file name migration", "user", t.Username, "platform", t.Platform, "renamed", n)
		}
	}
	return changed
}

// NormalizeTikTokNames gives the videos of an account their canonical names and returns how many it renamed.
func NormalizeTikTokNames(t library.Target) int {
	renamed := 0
	for _, f := range t.Files() {
		id, ext, ok := library.VideoID("tiktok", f.Name)
		if !ok {
			continue
		}
		want := ttCanonicalName(id, ext)
		if want == f.Name {
			continue
		}
		// a duplicate stays where it is
		if _, err := os.Stat(t.Path(want)); err == nil {
			continue
		}
		if err := t.RenameFile(f.Name, want); err != nil {
			slog.Warn("Failed to rename TikTok video", "user", t.Username, "platform", t.Platform, "file", f.Name, "error", err)
			continue
		}
		renamed++
	}
	return renamed
}

// ttCanonicalName is <date>_<id>.<ext> with the date taken from the id: its upper 32 bits carry the creation time.
func ttCanonicalName(id, ext string) string {
	n, _ := strconv.ParseUint(id, 10, 64)
	return datePrefix(time.Unix(int64(n>>32), 0)) + id + "." + ext
}
