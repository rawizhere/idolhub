package main

import (
	"archive/zip"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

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

// handleMediaZip takes a form post and streams an uncompressed zip; with check=1 it only reports files it cannot read.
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
		unreadable := slices.DeleteFunc(names, func(name string) bool {
			f, err := t.OpenMedia(name)
			if err == nil {
				_ = f.Close()
			}
			return err == nil
		})
		if len(unreadable) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "Could not read " + strconv.Itoa(len(unreadable)) + " of the selected files", "files": unreadable})
			return
		}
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

// handleMediaDelete removes selected files and their thumbnails. A later full resync may fetch them again.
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
	var result library.DeleteResult
	err = a.orch.WhileIdle(t.Platform, t.Username, func() (err error) {
		result, err = t.DeleteSelected(req.Files)
		if len(result.Gone) > 0 {
			a.mediaIndex.Removed(t.Platform, t.Username, result)
		}
		return err
	})
	if errors.Is(err, orchestrator.ErrBusy) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if errors.Is(err, library.ErrUnavailable) {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		slog.Warn("Failed to update the download archive", "user", t.Username, "platform", t.Platform, "error", err)
	}
	slog.Info("Deleted selected media", "user", t.Username, "platform", t.Platform, "count", result.Deleted)

	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"deleted": result.Deleted, "absent": result.Absent, "failed": result.Failed, "error": "Failed to update the download archive"})
		return
	}
	writeJSON(w, http.StatusOK, result)
}
