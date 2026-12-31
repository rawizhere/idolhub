package main

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/library"
	"idolhub/internal/orchestrator"
)

const maxBulkFiles = 100_000

func openTarget(platform, username string) (library.Target, error) {
	return library.Open(platform, username, config.GetConfig().ThumbnailsDir)
}

func (a *App) handleMedia(w http.ResponseWriter, r *http.Request) {
	t, err := openTarget(r.PathValue("platform"), r.PathValue("username"))
	name := r.PathValue("file")
	if err != nil || !library.VisibleName(name) {
		http.NotFound(w, r)
		return
	}
	f, err := t.OpenMedia(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveRegular(w, r, f, "private, max-age=300")
}

func serveRegular(w http.ResponseWriter, r *http.Request, f *os.File, cache string) {
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", cache)
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func (a *App) handleThumbnail(w http.ResponseWriter, r *http.Request) {
	t, err := openTarget(r.PathValue("platform"), r.PathValue("username"))
	name := r.PathValue("file")
	if err != nil || !library.VisibleName(name) {
		http.NotFound(w, r)
		return
	}
	f, err := t.OpenThumbnail(r.Context(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveRegular(w, r, f, "public, max-age=86400")
}

func openSelection(platform, username string, names []string) (library.Target, error) {
	if len(names) == 0 || len(names) > maxBulkFiles {
		return library.Target{}, errors.New("select between 1 and " + strconv.Itoa(maxBulkFiles) + " files")
	}
	for _, n := range names {
		if !library.VisibleName(n) {
			return library.Target{}, errors.New("invalid filename: " + n)
		}
	}
	return openTarget(platform, username)
}

// handleMediaZip streams the selected files as an uncompressed zip; media is already compressed.
// It takes a regular form post so the browser handles the download natively. With check=1 it only validates the request.
func (a *App) handleMediaZip(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBulkBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	names := r.PostForm["file"]
	// one field for all names: Go rejects forms with more than 10000 fields
	if list := r.PostForm.Get("files"); list != "" {
		names = strings.Split(list, ",")
	}
	t, err := openSelection(r.PostForm.Get("platform"), r.PostForm.Get("username"), names)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.PostForm.Get("check") != "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+t.Username+"-"+strconv.Itoa(len(names))+`-files.zip"`)
	zw := zip.NewWriter(w)
	for _, name := range names {
		if err := addZipFile(zw, t, name); err != nil {
			// headers are gone already; a truncated archive is the only signal left
			slog.Warn("Zip export aborted", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
			panic(http.ErrAbortHandler)
		}
	}
	if err := zw.Close(); err != nil {
		slog.Warn("Zip export failed to finish", "error", err)
		panic(http.ErrAbortHandler)
	}
}

func addZipFile(zw *zip.Writer, t library.Target, name string) error {
	f, err := t.OpenMedia(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	hdr, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	hdr.Method = zip.Store
	dst, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, f)
	return err
}

type mediaDeleteRequest struct {
	Platform string   `json:"platform"`
	Username string   `json:"username"`
	Files    []string `json:"files"`
}

// The UI offers the undo for 10 seconds; the rest covers a slow click or connection.
const undoWindow = 15 * time.Second

// handleMediaDelete hides the selected files at once and deletes them for good after undoWindow. A later full resync may fetch them again.
func (a *App) handleMediaDelete(w http.ResponseWriter, r *http.Request) {
	var req mediaDeleteRequest
	if err := decodeJSONUpTo(maxBulkBodyBytes, w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := openSelection(req.Platform, req.Username, req.Files)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp := struct {
		library.DeleteResult
		Undo  string `json:"undo,omitempty"`
		Error string `json:"error,omitempty"`
	}{}
	err = a.orch.WhileIdle(t.Platform, t.Username, func() (err error) {
		resp.DeleteResult, resp.Undo, err = t.Trash(req.Files, undoWindow)
		return err
	})
	if errors.Is(err, orchestrator.ErrBusy) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	slog.Info("Deleted selected media", "user", t.Username, "platform", t.Platform, "count", resp.Deleted)
	a.mediaIndex.Invalidate(t.Platform, t.Username)
	if resp.Undo != "" {
		time.AfterFunc(undoWindow, func() { a.settleTrash(t) })
	}
	status := http.StatusOK
	if err != nil {
		slog.Warn("Failed to finish deleting media", "user", t.Username, "platform", t.Platform, "error", err)
		status, resp.Error = http.StatusInternalServerError, "Failed to finish deleting the files"
	}
	writeJSON(w, status, resp)
}

// handleMediaUndo brings back the files of one delete. A running sync delays the restore but cannot cancel it.
func (a *App) handleMediaUndo(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Undo string `json:"undo"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := library.ClaimUndo(req.Undo, config.GetConfig().ThumbnailsDir)
	switch {
	case errors.Is(err, library.ErrInvalidName):
		http.Error(w, "invalid undo token", http.StatusBadRequest)
		return
	case errors.Is(err, fs.ErrNotExist):
		http.Error(w, "the files are already deleted for good", http.StatusGone)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	err = a.orch.WhileIdle(t.Platform, t.Username, func() error {
		_, err := t.SettleTrash()
		return err
	})
	if errors.Is(err, orchestrator.ErrBusy) {
		go a.settleTrash(t)
		writeJSON(w, http.StatusAccepted, map[string]bool{"pending": true})
		return
	}
	a.mediaIndex.Invalidate(t.Platform, t.Username)
	if err != nil {
		slog.Error("Failed to restore deleted media", "user", t.Username, "platform", t.Platform, "error", err)
		http.Error(w, "some files could not be restored; they are kept and retried at the next start", http.StatusInternalServerError)
		return
	}
	slog.Info("Restored deleted media", "user", t.Username, "platform", t.Platform)
	writeJSON(w, http.StatusOK, map[string]bool{"pending": false})
}

// settleTrash waits for the account to be idle, then restores or deletes its hidden files. Whatever a shutdown interrupts is settled at the next start.
func (a *App) settleTrash(t library.Target) {
	var next time.Time
	err := a.orch.WhenIdle(context.Background(), t.Platform, t.Username, func() (err error) {
		next, err = t.SettleTrash()
		return err
	})
	a.mediaIndex.Invalidate(t.Platform, t.Username)
	if err != nil {
		slog.Error("Failed to settle deleted media, retrying at the next start", "user", t.Username, "platform", t.Platform, "error", err)
	}
	if !next.IsZero() {
		time.AfterFunc(time.Until(next), func() { a.settleTrash(t) })
	}
}
