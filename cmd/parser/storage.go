package main

import (
	"errors"
	"log/slog"
	"net/http"

	"idolhub/internal/config"
	"idolhub/internal/library"
)

type targetUsage struct {
	Platform   string `json:"platform"`
	Username   string `json:"username"`
	Files      int    `json:"files"`
	Bytes      int64  `json:"bytes"`
	ThumbBytes int64  `json:"thumb_bytes"`
}

func (a *App) handleStorage(w http.ResponseWriter, r *http.Request) {
	cfg := config.GetConfig()
	volume := a.mediaIndex.Volume()
	resp := struct {
		Targets       []targetUsage `json:"targets"`
		TotalBytes    int64         `json:"total_bytes"`
		FreeBytes     int64         `json:"free_bytes,omitempty"`
		Quarantine    library.Usage `json:"quarantine"`
		ThumbnailsDir string        `json:"thumbnails_dir"`
		SidecarURL    string        `json:"instagram_sidecar_url"`
	}{
		Targets:       []targetUsage{},
		FreeBytes:     volume.FreeBytes,
		Quarantine:    volume.Quarantine,
		ThumbnailsDir: cfg.ThumbnailsDir,
		SidecarURL:    cfg.InstagramSidecarURL,
	}
	for _, acc := range cfg.Accounts {
		if _, err := library.Open(acc.Platform, acc.Username, cfg.ThumbnailsDir); err != nil {
			slog.Warn("Skipping an account in the storage report", "user", acc.Username, "platform", acc.Platform, "error", err)
			continue
		}
		media, thumbs := a.mediaIndex.Usage(acc.Platform, acc.Username)
		resp.Targets = append(resp.Targets, targetUsage{Platform: acc.Platform, Username: acc.Username, Files: media.Files, Bytes: media.Bytes, ThumbBytes: thumbs.Bytes})
		resp.TotalBytes += media.Bytes + thumbs.Bytes
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleQuarantineClear deletes media set aside by the integrity check; its targets were already re-queued for a full sync.
func (a *App) handleQuarantineClear(w http.ResponseWriter, r *http.Request) {
	if err := library.ClearQuarantine(); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, library.ErrUnavailable) {
			status = http.StatusServiceUnavailable
		}
		jsonError(w, status, err.Error())
		return
	}
	a.mediaIndex.QuarantineCleared()
	slog.Info("Cleared quarantined media")
	w.WriteHeader(http.StatusNoContent)
}
