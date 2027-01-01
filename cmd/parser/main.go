package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/gallery"
	"idolhub/internal/igbrowser"
	"idolhub/internal/library"
	"idolhub/internal/orchestrator"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

//go:embed all:web/static
var staticAssets embed.FS

const (
	maxBodyBytes     = 1 << 20
	maxBulkBodyBytes = 32 << 20
)

type App struct {
	settingsMu sync.Mutex
	orch       *orchestrator.Orchestrator
	mediaIndex *gallery.Index
	st         *store.Store
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// fonts are vendored under /static/fonts; an explicit font-src replaces default-src, so it must name 'self'
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' data: https://img.youtube.com https://pbs.twimg.com https://*.cdninstagram.com https://*.fbcdn.net; media-src 'self'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

var gzipPool = sync.Pool{
	New: func() any {
		gz, _ := gzip.NewWriterLevel(nil, 5)
		return gz
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz *gzip.Writer

	wroteHeader bool
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	h := g.Header()
	if code >= 200 && code != 204 && code != 304 && code != 206 && h.Get("Content-Encoding") == "" && compressibleType(h.Get("Content-Type")) {
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		g.gz = gzipPool.Get().(*gzip.Writer)
		g.gz.Reset(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		return g.gz.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

func (g *gzipResponseWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func compressibleType(ct string) bool {
	base, _, _ := strings.Cut(ct, ";")
	switch base {
	case "", "text/event-stream":
		return false
	}
	return strings.HasPrefix(base, "text/") ||
		base == "application/json" ||
		base == "application/javascript" ||
		base == "application/xml" ||
		base == "image/svg+xml"
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func acceptsGzip(h http.Header) bool {
	for _, line := range h.Values("Accept-Encoding") {
		for token := range strings.SplitSeq(line, ",") {
			enc, params, err := mime.ParseMediaType(token)
			if err != nil || enc != "gzip" {
				continue
			}
			q, ok := params["q"]
			if !ok {
				return true
			}
			quality, err := strconv.ParseFloat(q, 64)
			return err == nil && quality > 0 && quality <= 1
		}
	}
	return false
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || r.Header.Get("Range") != "" || r.URL.Path == "/api/events" || strings.HasPrefix(r.URL.Path, "/media/") || !acceptsGzip(r.Header) {
			next.ServeHTTP(w, r)
			return
		}
		g := &gzipResponseWriter{ResponseWriter: w}
		defer func() {
			if g.gz != nil {
				_ = g.gz.Close()
				g.gz.Reset(nil)
				gzipPool.Put(g.gz)
			}
		}()
		next.ServeHTTP(g, r)
	})
}

func protectHost(next http.Handler) http.Handler {
	allowed := map[string]bool{"localhost": true}
	addr, _, _ := net.SplitHostPort(os.Getenv("ADDR"))
	for _, host := range strings.Split(os.Getenv("ALLOWED_HOSTS")+","+addr, ",") {
		if host = strings.TrimSpace(host); host != "" {
			allowed[strings.ToLower(host)] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		// Literal IPs need no DNS lookup and support LAN and Docker clients.
		if !allowed[host] && net.ParseIP(strings.Trim(host, "[]")) == nil {
			http.Error(w, "Host not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeJSONUpTo(maxBodyBytes, w, r, v)
}

func decodeJSONUpTo(limit int64, w http.ResponseWriter, r *http.Request, v any) error {
	if typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || typ != "application/json" {
		return errors.New("expected application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return json.NewDecoder(r.Body).Decode(v)
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", a.serveStatic())
	mux.HandleFunc("GET /api/platforms", a.handlePlatforms)
	mux.HandleFunc("GET /api/config", a.handleConfigGet)
	mux.HandleFunc("POST /api/config", a.handleConfigPost)
	mux.HandleFunc("GET /api/progress", a.handleProgress)
	mux.HandleFunc("GET /api/instagram/session", a.handleIGSessionStatus)
	mux.HandleFunc("POST /api/scrape/start", a.handleScrapeStart)
	mux.HandleFunc("POST /api/scrape/cancel", a.handleScrapeCancel)
	mux.HandleFunc("POST /api/scrape/clear", a.handleScrapeClear)
	mux.HandleFunc("GET /api/gallery/meta", a.handleGalleryMeta)
	mux.HandleFunc("GET /api/search", a.handleGlobalSearchAPI)
	mux.HandleFunc("GET /api/recent", a.handleRecent)
	mux.HandleFunc("POST /api/media/zip", a.handleMediaZip)
	mux.HandleFunc("POST /api/media/delete", a.handleMediaDelete)
	mux.HandleFunc("POST /api/media/undo", a.handleMediaUndo)
	mux.HandleFunc("GET /api/accounts", a.handleAccountsList)
	mux.HandleFunc("POST /api/accounts", a.handleAccountCreate)
	mux.HandleFunc("GET /api/accounts/export", a.handleAccountsExport)
	mux.HandleFunc("POST /api/accounts/import", a.handleAccountsImport)
	mux.HandleFunc("PATCH /api/accounts/{platform}/{username}", a.handleAccountPatch)
	mux.HandleFunc("DELETE /api/accounts/{platform}/{username}", a.handleAccountDelete)
	mux.HandleFunc("GET /api/accounts/{platform}/{username}/runs", a.handleAccountRuns)
	mux.HandleFunc("GET /api/accounts/{platform}/{username}/filter-preview", a.handleFilterPreview)
	mux.HandleFunc("GET /api/lookup", a.handleLookup)
	mux.HandleFunc("POST /api/sessions/{platform}/check", a.handleSessionCheck)
	mux.HandleFunc("GET /api/storage", a.handleStorage)
	mux.HandleFunc("POST /api/storage/quarantine/clear", a.handleQuarantineClear)
	mux.Handle("GET /api/events", a.orch.SSEHandler())
	mux.HandleFunc("GET /gallery/{platform}/{username}", a.handleGalleryFiles)
	mux.HandleFunc("GET /gallery/{platform}/{username}/page/{page}", a.handleGalleryFiles)
	mux.HandleFunc("GET /gallery/{platform}/{username}/names", a.handleGalleryNames)
	mux.HandleFunc("GET /gallery/{platform}/{username}/posts", a.handleGalleryPosts)
	mux.HandleFunc("GET /gallery/{platform}/{username}/posts/page/{page}", a.handleGalleryPosts)
	mux.HandleFunc("GET /media/{platform}/{username}/{file}", a.handleMedia)
	mux.HandleFunc("GET /media/{platform}/{username}/thumbnails/{file}", a.handleThumbnail)
	return securityHeaders(protectHost(http.NewCrossOriginProtection().Handler(gzipMiddleware(mux))))
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))

	migCtx, migCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer migCancel()
	st, err := store.Open("configs/idolhub.db")
	if err != nil {
		slog.Error("Failed to open store", "error", err)
		os.Exit(1)
	}

	if err := config.LoadConfig(st); err != nil {
		slog.Error("Failed to load configuration", "error", err)
		os.Exit(1)
	}

	mediaIndex := gallery.NewIndex(st.Posts)
	mediaIndex.Load(migCtx)
	orch := orchestrator.New(mediaIndex, st, scraper.Scrape)
	orch.Start()
	cfg := config.GetConfig()
	slog.Info("Configuration loaded successfully", "targets_count", len(cfg.Accounts), "auto_sync_interval_hours", cfg.AutoSyncInterval)
	app := &App{
		orch:       orch,
		mediaIndex: mediaIndex,
		st:         st,
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if !strings.HasPrefix(port, ":") {
		port = ":" + port
	}

	if addr := os.Getenv("ADDR"); addr != "" {
		port = addr
	}
	srv := &http.Server{
		Addr:              port,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		slog.Info("Starting IdolHub dashboard server", "addr", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Server stopped unexpectedly", "error", err)
			os.Exit(1)
		}
	}()

	// Before any sync: a scrape of an unmigrated account would adopt and rename the same files concurrently.

	thumbsDir := cfg.ThumbnailsDir
	diskErr := mediaIndex.MarkDisk(migCtx)
	for _, migrate := range []func(){
		func() {
			for _, u := range scraper.MigrateInstagramVideoNames(migCtx, st.Posts, thumbsDir) {
				refreshGallery(mediaIndex, "instagram", u)
			}
		},
		func() {
			for _, u := range scraper.MigrateTikTokNames(thumbsDir) {
				refreshGallery(mediaIndex, "tiktok", u)
			}
		},
		func() { scraper.LinkPostFiles(migCtx, st.Posts, thumbsDir, orch.RequestFullResync) },
	} {
		if diskErr == nil {
			diskErr = library.CheckDisk()
		}
		if diskErr == nil {
			migrate()
		}
	}
	var background sync.WaitGroup
	background.Go(func() { mediaIndex.Run(migCtx) })
	integrityFailed := false
	if migCtx.Err() == nil && diskErr == nil {
		affected, err := library.QuarantineIncomplete(thumbsDir, func(platform, user string, fn func() error) error {
			if err := migCtx.Err(); err != nil {
				return err
			}
			if err := library.CheckDisk(); err != nil {
				return err
			}
			if err := orch.RequireFullResync(platform, user); err != nil {
				return err
			}
			return fn()
		})
		for _, t := range affected {
			refreshGallery(mediaIndex, t.Platform, t.Username)
		}
		if errors.Is(err, library.ErrUnavailable) {
			diskErr = err
		} else if err != nil {
			slog.Error("Media integrity check failed", "error", err)
			integrityFailed = true
			migCancel()
		}
	}
	if diskErr != nil && migCtx.Err() == nil {
		slog.Error("Skipping the media migrations until the next start", "error", diskErr)
	}
	if migCtx.Err() == nil {
		orch.Open()
		go app.recoverTrash(thumbsDir)
	}

	guard := func(platform, username string, fn func() error) error {
		return orch.WhenIdle(migCtx, platform, username, func() error {
			if err := library.CheckDisk(); err != nil {
				return err
			}
			return fn()
		})
	}
	background.Go(func() {
		if migCtx.Err() != nil || diskErr != nil {
			return
		}
		background.Go(func() { library.MigrateThumbnails(thumbsDir, guard) })
		background.Go(func() { scraper.MigrateVideoCodecs(migCtx, st.Originals, thumbsDir, guard) })
		// opt-in: it sends the link of every archived video to tikwm.com and needs more disk space
		if os.Getenv("TIKTOK_UPGRADE") == "1" {
			background.Go(func() {
				scraper.MigrateTikTokOriginals(migCtx, st.Originals, thumbsDir, guard, func(platform, username string) {
					refreshGallery(mediaIndex, platform, username)
				})
			})
		}
		scraper.MigrateTwitterOrigPhotos(migCtx, st.Settings, thumbsDir, guard, func(platform, username string) {
			refreshGallery(mediaIndex, platform, username)
		})
	})

	<-migCtx.Done()
	slog.Info("Shutting down")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	orch.ShutdownSSE()
	stopCtx, stopCancel := context.WithTimeout(shutdownCtx, 5*time.Second)
	orch.Shutdown(stopCtx)
	migrated := make(chan struct{})
	go func() {
		background.Wait()
		close(migrated)
	}()
	select {
	case <-migrated:
	case <-stopCtx.Done():
		slog.Warn("Background work did not stop in time")
	}
	stopCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("Server shutdown failed", "error", err)
	}
	if err := st.Close(); err != nil {
		slog.Warn("Failed to close store", "error", err)
	}
	if integrityFailed {
		os.Exit(1)
	}
	slog.Info("Server exited gracefully")
}

func refreshGallery(index *gallery.Index, platform, username string) {
	if err := index.Invalidate(platform, username); err != nil {
		slog.Warn("Failed to refresh the gallery", "platform", platform, "user", username, "error", err)
	}
}

func init() {
	for ext, typ := range map[string]string{
		".mp4":  "video/mp4",
		".m4v":  "video/mp4",
		".webm": "video/webm",
		".mov":  "video/quicktime",
	} {
		_ = mime.AddExtensionType(ext, typ)
	}
}

var staticETags = buildStaticETags()

func buildStaticETags() map[string]string {
	etags := make(map[string]string)
	err := fs.WalkDir(staticAssets, "web/static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := staticAssets.ReadFile(path)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(data)
		etags[strings.TrimPrefix(path, "web/static/")] = `"` + hex.EncodeToString(sum[:16]) + `"`
		return nil
	})
	if err != nil {
		slog.Warn("Failed to hash embedded assets", "error", err)
	}
	return etags
}

func (a *App) serveStatic() http.Handler {
	sub, _ := fs.Sub(staticAssets, "web/static")
	fileServer := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/static"), "/")
		if name == "" {
			name = "index.html"
		}
		if etag, ok := staticETags[name]; ok {
			// app code revalidates on every load so a deploy is picked up without cache-busting query strings; vendored files rarely change
			if strings.HasPrefix(name, "vendor/") || strings.HasPrefix(name, "fonts/") {
				w.Header().Set("Cache-Control", "max-age=86400")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			// the file server answers If-None-Match with 304 once the ETag header is set
			w.Header().Set("ETag", etag)
		}
		if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/static")
		fileServer.ServeHTTP(w, r)
	})
}

func (a *App) handleIGSessionStatus(w http.ResponseWriter, r *http.Request) {
	url := config.GetConfig().InstagramSidecarURL
	if url == "" {
		writeJSON(w, http.StatusOK, map[string]string{"session": "sidecar-not-configured"})
		return
	}
	st, err := igbrowser.New(url).Status(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"session": "sidecar-unreachable", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

type ProgressResponse struct {
	NextAutoSync     *time.Time                  `json:"next_auto_sync"`
	Targets          []orchestrator.TaskProgress `json:"targets"`
	GlobalLogs       []orchestrator.TaskLog      `json:"global_logs"`
	LastSync         string                      `json:"last_sync"`
	AutoSyncInterval int                         `json:"auto_sync_interval"`
}

func (a *App) handleProgress(w http.ResponseWriter, r *http.Request) {
	c := config.GetConfig()
	writeJSON(w, http.StatusOK, ProgressResponse{
		NextAutoSync:     a.orch.NextAutoSync(),
		Targets:          a.orch.GetAllProgress(c.Accounts),
		GlobalLogs:       a.orch.GetGlobalLogs(),
		LastSync:         a.orch.LastSyncTime().Format(time.RFC3339),
		AutoSyncInterval: c.AutoSyncInterval,
	})
}

type scrapeRequest struct {
	Username string `json:"username"`
	// Platform narrows the request to one target; empty means every account with that username.
	Platform  string `json:"platform,omitempty"`
	ForceFull bool   `json:"force_full,omitempty"`
}

func (a *App) handleScrapeStart(w http.ResponseWriter, r *http.Request) {
	var req scrapeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	all := req.Username == "all"
	var targets []config.Account
	for _, acc := range config.GetConfig().Accounts {
		if all || strings.EqualFold(acc.Username, req.Username) && (req.Platform == "" || acc.Platform == req.Platform) {
			targets = append(targets, acc)
		}
	}
	if !all && len(targets) == 0 {
		http.Error(w, "Account not found in settings", http.StatusNotFound)
		return
	}

	status := orchestrator.Unavailable
	results := make(map[string]orchestrator.Admission, len(targets))
	for i, acc := range targets {
		result := a.orch.StartScrape(acc.Platform, acc.Username, req.ForceFull)
		results[acc.Platform+"/"+acc.Username] = result
		if i == 0 {
			status = result
		} else if status != result {
			status = "mixed"
		}
	}
	target := req.Username
	if !all {
		target = targets[0].Username
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": status, "target": target, "results": results})
}

type clearRequest struct {
	Username string `json:"username"`
	Platform string `json:"platform"`
}

func (a *App) handleScrapeCancel(w http.ResponseWriter, r *http.Request) {
	var req scrapeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Username == "" {
		http.Error(w, "Missing username", http.StatusBadRequest)
		return
	}

	slog.Info("Cancelling active sync", "user", req.Username, "platform", req.Platform)
	status := "not_running"
	if a.orch.CancelScrape(req.Platform, req.Username) {
		status = "cancelled"
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status, "target": req.Username})
}

func (a *App) handleScrapeClear(w http.ResponseWriter, r *http.Request) {
	var req clearRequest
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if req.Username == "" || req.Platform == "" {
		http.Error(w, "Missing platform or username", http.StatusBadRequest)
		return
	}
	cfg := config.GetConfig()
	i := findAccount(cfg.Accounts, req.Platform, req.Username)
	if i < 0 {
		http.Error(w, "Account not found in settings", http.StatusNotFound)
		return
	}
	platform, username := cfg.Accounts[i].Platform, cfg.Accounts[i].Username
	files, err := library.Open(platform, username, cfg.ThumbnailsDir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	slog.Info("Clearing downloaded files for target", "user", username, "platform", platform)
	err = a.orch.WhileIdle(platform, username, func() error {
		err := files.Clear()
		if errors.Is(err, library.ErrUnavailable) {
			return err
		}
		a.orch.ResetTarget(platform, username)
		if err != nil {
			refreshGallery(a.mediaIndex, platform, username)
			return err
		}
		a.mediaIndex.Cleared(platform, username)
		return nil
	})
	switch {
	case errors.Is(err, orchestrator.ErrBusy):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case errors.Is(err, library.ErrUnavailable):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	case err != nil:
		slog.Warn("Failed to delete the target's files", "user", username, "platform", platform, "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared", "target": username})
}
