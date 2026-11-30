package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lucacicii/herdr-code/internal/agentsessions"
	appfs "github.com/lucacicii/herdr-code/internal/fs"
	appgit "github.com/lucacicii/herdr-code/internal/git"
	"github.com/lucacicii/herdr-code/internal/happ"
	"github.com/lucacicii/herdr-code/internal/hc"
	"github.com/lucacicii/herdr-code/internal/workspace"
)

type Config struct {
	Addr           string
	SocketPath     string
	Token          string
	StaticFS       fs.FS
	Version        string
	AllowedOrigins []string
	// WorkspaceConfigPath overrides where workspace pins persist (default: ~/.config/herdr-code/workspaces.json).
	WorkspaceConfigPath string
	// HerdrAppPath overrides the Herdr app CLI used to put terminals into app spaces.
	HerdrAppPath string
}

type Server struct {
	cfg        Config
	hc         *hc.Client
	workspaces *workspace.Manager
	herdrApp   *happ.Client
	sessions   *agentsessions.Index
	hub        *EventHub
	watcher    *appfs.Watcher
	upgrader   websocket.Upgrader
	mux        *http.ServeMux
}

func New(cfg Config) *Server {
	hcClient := hc.NewClient(cfg.SocketPath)
	hub := NewEventHub()
	wsMgr := workspace.NewManager(hcClient, cfg.WorkspaceConfigPath)
	watcher := appfs.NewWatcher(func(wsID, root string, paths []string) {
		hub.Broadcast(map[string]any{
			"type":         "fs.changed",
			"workspace_id": wsID,
			"paths":        paths,
			"timestamp":    time.Now().UnixMilli(),
		})
	})

	herdrApp := happ.New(cfg.HerdrAppPath)
	// Rows follow the app's own space list when the app CLI is available.
	wsMgr.SetSpaceLister(appSpaces{c: herdrApp})

	s := &Server{
		cfg:        cfg,
		hc:         hcClient,
		workspaces: wsMgr,
		herdrApp:   herdrApp,
		sessions:   agentsessions.New(agentsessions.DefaultRoots()),
		hub:        hub,
		watcher:    watcher,
		mux:        http.NewServeMux(),
	}
	s.upgrader = websocket.Upgrader{
		ReadBufferSize:  32 * 1024,
		WriteBufferSize: 32 * 1024,
		CheckOrigin: func(r *http.Request) bool {
			return s.isAllowedRequestOrigin(r)
		},
	}

	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.withSecurityHeaders(s.mux)
}

func (s *Server) Close() {
	s.watcher.Close()
}

func (s *Server) isAllowedRequestOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		return true
	}
	for _, allowed := range s.cfg.AllowedOrigins {
		allowed = strings.TrimSpace(allowed)
		if allowed == "" {
			continue
		}
		if strings.EqualFold(origin, allowed) || strings.EqualFold(host, allowed) {
			return true
		}
	}
	// When token auth is enabled, allow same-host browser requests (e.g. Tailscale / LAN)
	if s.cfg.Token != "" && r.Host != "" && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	return false
}

func (s *Server) authorizeRequest(r *http.Request) bool {
	if !s.isAllowedRequestOrigin(r) {
		return false
	}
	if s.cfg.Token == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	candidate := ""
	if strings.HasPrefix(auth, prefix) {
		candidate = strings.TrimPrefix(auth, prefix)
	} else if q := r.URL.Query().Get("token"); q != "" {
		candidate = q
	}
	if len(candidate) != len(s.cfg.Token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.cfg.Token)) == 1
}

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authJSON(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorizeRequest(r) {
			writeJSONError(w, http.StatusUnauthorized, errors.New("unauthorized"))
			return
		}
		fn(w, r)
	}
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/health", s.handleHealth)

	// Workspaces
	s.mux.HandleFunc("GET /api/workspaces", s.authJSON(s.handleListWorkspaces))
	s.mux.HandleFunc("POST /api/workspaces", s.authJSON(s.handleAddWorkspace))
	s.mux.HandleFunc("POST /api/workspaces/{id}/pin", s.authJSON(s.handlePinWorkspace))
	s.mux.HandleFunc("POST /api/workspaces/{id}/watch", s.authJSON(s.handleWatchWorkspace))
	s.mux.HandleFunc("POST /api/workspaces/{id}/adopt", s.authJSON(s.handleAdoptWorkspace))

	// Local directory picker helper
	s.mux.HandleFunc("GET /api/fs/browse", s.authJSON(s.handleBrowseLocalDirs))
	// Terminal links hand a path to the operating system.
	s.mux.HandleFunc("POST /api/fs/reveal", s.authJSON(s.handleRevealPath))
	// Sidebar spaces open their own directory in the desktop's file manager.
	s.mux.HandleFunc("POST /api/fs/open", s.authJSON(s.handleOpenPath))

	// Workspace files & search
	s.mux.HandleFunc("GET /api/workspaces/{id}/tree", s.authJSON(s.handleWorkspaceTree))
	s.mux.HandleFunc("GET /api/workspaces/{id}/files/search", s.authJSON(s.handleWorkspaceSearch))
	s.mux.HandleFunc("GET /api/workspaces/{id}/file", s.authJSON(s.handleWorkspaceFile))

	// Workspace git
	s.mux.HandleFunc("GET /api/workspaces/{id}/git/status", s.authJSON(s.handleGitStatus))

	// Terminals & templates
	s.mux.HandleFunc("GET /api/herdr/spaces", s.authJSON(s.handleHerdrSpaces))
	// Spaces belong to the app: it creates, renames and closes them, we only ask.
	s.mux.HandleFunc("POST /api/herdr/spaces", s.authJSON(s.handleCreateSpace))
	s.mux.HandleFunc("POST /api/herdr/spaces/{id}/rename", s.authJSON(s.handleRenameSpace))
	s.mux.HandleFunc("GET /api/settings/dependencies", s.authJSON(s.handleGetDependencies))
	s.mux.HandleFunc("POST /api/settings/dependencies/install", s.authJSON(s.handleInstallDependency))
	s.mux.HandleFunc("GET /api/templates", s.authJSON(s.handleListTemplates))
	s.mux.HandleFunc("GET /api/terminals", s.authJSON(s.handleListTerminals))
	s.mux.HandleFunc("GET /api/sessions", s.authJSON(s.handleListSessions))
	s.mux.HandleFunc("POST /api/terminals", s.authJSON(s.handleCreateTerminal))
	s.mux.HandleFunc("POST /api/terminals/{id}/move-space", s.authJSON(s.handleMoveTerminalToSpace))
	s.mux.HandleFunc("POST /api/terminals/{id}/send", s.authJSON(s.handleSendTerminal))
	s.mux.HandleFunc("GET /api/terminals/{id}/output", s.authJSON(s.handleTerminalOutput))
	s.mux.HandleFunc("POST /api/terminals/{id}/keys", s.authJSON(s.handleKeysTerminal))
	s.mux.HandleFunc("POST /api/terminals/{id}/label", s.authJSON(s.handleLabelTerminal))
	s.mux.HandleFunc("POST /api/terminals/{id}/interrupt", s.authJSON(s.handleInterruptTerminal))
	s.mux.HandleFunc("POST /api/terminals/{id}/kill", s.authJSON(s.handleKillTerminal))
	s.mux.HandleFunc("DELETE /api/terminals/{id}", s.authJSON(s.handleRemoveTerminal))

	// WebSockets
	s.mux.HandleFunc("GET /ws/events", s.handleEventsWS)
	s.mux.HandleFunc("GET /ws/terminal/{id}", s.handleTerminalWS)

	// Static SPA
	if s.cfg.StaticFS != nil {
		s.mux.Handle("/", s.handleSPA(s.cfg.StaticFS))
	}
}

func (s *Server) handleSPA(staticFS fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(staticFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/ws/") {
			http.NotFound(w, r)
			return
		}
		clean := strings.TrimPrefix(filepath.Clean(r.URL.Path), "/")
		if clean == "" || clean == "." {
			clean = "index.html"
		}
		if f, err := staticFS.Open(clean); err == nil {
			_ = f.Close()
			if strings.HasSuffix(clean, ".webmanifest") {
				w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
			} else if clean == "sw.js" {
				w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
			}
			fileServer.ServeHTTP(w, r)
			return
		}
		// Fallback to index.html for SPA routes
		indexBytes, err := fs.ReadFile(staticFS, "index.html")
		if err != nil {
			http.Error(w, "frontend assets not built", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexBytes)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	st, err := s.hc.ServerStatus(ctx)
	resp := map[string]any{
		"ok":            true,
		"version":       s.cfg.Version,
		"socket":        s.hc.SocketPath(),
		"auth_required": s.cfg.Token != "",
		"hc_connected":  err == nil,
	}
	if err == nil {
		resp["hc_version"] = st.Version
		resp["hc_core"] = st.Core
		resp["live_terminals"] = st.Live
	} else {
		resp["hc_error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	opts := workspace.ListOptions{
		IncludeFinished: r.URL.Query().Get("include_finished") == "1",
	}
	list, err := s.workspaces.List(r.Context(), opts)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": list})
}

func (s *Server) handleAddWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Pin  *bool  `json:"pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	pin := true
	if body.Pin != nil {
		pin = *body.Pin
	}
	path := expandTilde(strings.TrimSpace(body.Path))
	ws, err := s.workspaces.Add(r.Context(), path, pin)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspace": ws})
}

func (s *Server) handlePinWorkspace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Pinned bool `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.workspaces.SetPinned(id, body.Pinned); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleWatchWorkspace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws, err := s.workspaces.ResolveWorkspace(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err)
		return
	}
	if err := s.watcher.Watch(ws.ID, ws.Path); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "watching": ws.Path})
}

// appSpaces adapts the app CLI to workspace.SpaceLister.
type appSpaces struct{ c *happ.Client }

func (a appSpaces) List(ctx context.Context) ([]happ.Space, error) {
	list, err := a.c.List(ctx)
	if err != nil {
		return nil, err
	}
	return list.Spaces, nil
}

func (s *Server) handleAdoptWorkspace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	list, err := s.workspaces.List(r.Context(), workspace.ListOptions{})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	var target *workspace.Workspace
	for i := range list {
		if list[i].ID == id {
			target = &list[i]
			break
		}
	}
	if target == nil {
		writeJSONError(w, http.StatusNotFound, errors.New("workspace not found"))
		return
	}
	var terminals []string
	for _, terminal := range target.Terminals {
		if terminal.State == "live" {
			terminals = append(terminals, terminal.Address)
		}
	}
	if len(terminals) == 0 {
		writeJSONError(w, http.StatusBadRequest, errors.New("no live terminals to show in Herdr"))
		return
	}
	if !s.herdrApp.Available() {
		writeJSONError(w, http.StatusNotImplemented, happ.ErrUnavailable)
		return
	}
	result, err := s.herdrApp.Adopt(r.Context(), target.Name, target.Path, terminals)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	s.hub.Broadcast(map[string]any{
		"type":         "herdr.space.adopted",
		"workspace_id": target.ID,
		"space_id":     result.SpaceID,
		"timestamp":    time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleBrowseLocalDirs(w http.ResponseWriter, r *http.Request) {
	dir := strings.TrimSpace(r.URL.Query().Get("dir"))
	if dir == "" || dir == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			dir = home
		}
	} else {
		dir = expandTilde(dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	type dirEntry struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	dirs := make([]dirEntry, 0)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirs = append(dirs, dirEntry{
			Name: e.Name(),
			Path: filepath.Join(abs, e.Name()),
		})
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name)
	})
	parent := filepath.Dir(abs)
	if parent == abs {
		parent = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"current": abs,
		"parent":  parent,
		"dirs":    dirs,
	})
}

func (s *Server) handleWorkspaceTree(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws, err := s.workspaces.ResolveWorkspace(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err)
		return
	}
	rel := r.URL.Query().Get("path")
	showHidden := r.URL.Query().Get("hidden") == "1" || r.URL.Query().Get("hidden") == "true"
	entries, err := appfs.ListDir(ws.Path, rel, showHidden)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":    rel,
		"entries": entries,
	})
}

func (s *Server) handleWorkspaceSearch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws, err := s.workspaces.ResolveWorkspace(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err)
		return
	}
	q := r.URL.Query().Get("q")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	matches, err := appfs.SearchFiles(r.Context(), ws.Path, q, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": matches})
}

func (s *Server) handleWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws, err := s.workspaces.ResolveWorkspace(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err)
		return
	}
	rel := r.URL.Query().Get("path")
	file, err := appfs.ReadFile(ws.Path, rel)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, file)
}

func (s *Server) handleRevealPath(w http.ResponseWriter, r *http.Request) {
	s.handPathToOS(w, r, revealInOS)
}

// handleOpenPath opens the directory itself in the desktop's file manager, for
// sidebar rows whose whole point is the folder rather than one file inside it.
func (s *Server) handleOpenPath(w http.ResponseWriter, r *http.Request) {
	s.handPathToOS(w, r, openInOS)
}

// handPathToOS decodes the shared {path} body, validates it, and hands the
// absolute path to the given desktop opener.
func (s *Server) handPathToOS(w http.ResponseWriter, r *http.Request, open func(string) error) {
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	raw := strings.TrimSpace(body.Path)
	if raw == "" {
		writeJSONError(w, http.StatusBadRequest, errors.New("path required"))
		return
	}
	abs, err := filepath.Abs(expandTilde(raw))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := os.Stat(abs); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if err := open(abs); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": abs})
}

func (s *Server) handleGitStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws, err := s.workspaces.ResolveWorkspace(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err)
		return
	}
	st, err := appgit.GetStatus(r.Context(), ws.Path)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	templates, err := s.hc.ListTemplates(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": templates})
}

func (s *Server) handleListTerminals(w http.ResponseWriter, r *http.Request) {
	list, err := s.hc.ListTerminals(r.Context(), r.URL.Query().Get("all") == "1")
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// sessionRow is one conversation plus the space it belongs to, so the sidebar can
// list every session at once and filter it by space.
type sessionRow struct {
	agentsessions.Info
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
}

// handleListSessions lists conversations: one space's when workspace_id is given,
// every space's otherwise. Rows come from the terminals a space ran and, when it
// has none left (a closed space, or a conversation whose terminal is long gone),
// from the agents' own stores keyed by the space's directory.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	workspaceID := r.URL.Query().Get("workspace_id")
	rows, err := s.workspaces.List(r.Context(), workspace.ListOptions{IncludeFinished: true})
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	targets := rows
	if workspaceID != "" {
		targets = nil
		for _, row := range rows {
			if row.ID == workspaceID {
				targets = []workspace.Workspace{row}
				break
			}
		}
		if len(targets) == 0 {
			writeJSONError(w, http.StatusNotFound, errors.New("unknown workspace"))
			return
		}
	}

	out := make([]sessionRow, 0, 16)
	// One conversation is one row, however many spaces share its directory.
	seen := make(map[string]bool, 16)
	for _, row := range targets {
		for _, terminal := range row.Terminals {
			info := agentsessions.Describe(terminal, s.sessions)
			if info.SessionID != "" {
				if seen[info.SessionID] {
					continue
				}
				seen[info.SessionID] = true
			}
			out = append(out, sessionRow{Info: info, WorkspaceID: row.ID, WorkspaceName: row.Name})
		}
		if row.Path == "" {
			continue
		}
		for _, stored := range s.sessions.For(row.Path) {
			if stored.ID != "" {
				if seen[stored.ID] {
					continue
				}
				seen[stored.ID] = true
			}
			out = append(out, sessionRow{
				Info:          agentsessions.FromStored(stored),
				WorkspaceID:   row.ID,
				WorkspaceName: row.Name,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return sessionWhen(out[i].Info) > sessionWhen(out[j].Info) })
	writeJSON(w, http.StatusOK, out)
}

// sessionWhen is the timestamp a row sorts by: when it ended if it ended, else
// when it started. Stored sessions only know the latter.
func sessionWhen(info agentsessions.Info) uint64 {
	if info.FinishedMs > info.StartedMs {
		return info.FinishedMs
	}
	return info.StartedMs
}

// TerminalOutput replays what a terminal printed: live panes read from the core's
// scrollback, finished ones from the history it kept.
func (s *Server) handleTerminalOutput(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var lines uint = 2000
	if raw := r.URL.Query().Get("lines"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 32)
		if err == nil && parsed > 0 {
			lines = uint(parsed)
		}
	}
	output, err := s.hc.ReadTerminal(r.Context(), id, lines)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, output)
}

// Terminal programs choose a graphics protocol from the environment they
// inherit, and a pane inherits whatever launched the daemon. Started from
// Ghostty, every agent answers with Kitty graphics frames that xterm.js
// discards, so images vanish. Panes draw Sixel and iTerm2 inline images, so
// children get that identity and ask for the protocol explicitly.
var (
	paneEnvInherited = []string{
		"TERM_PROGRAM", "TERM_PROGRAM_VERSION", "GHOSTTY_RESOURCES_DIR", "GHOSTTY_BIN_DIR",
		"KITTY_WINDOW_ID", "KITTY_LISTEN_ON", "WEZTERM_PANE", "WEZTERM_EXECUTABLE",
		"ITERM_SESSION_ID", "ITERM_PROFILE", "VSCODE_PID", "ALACRITTY_WINDOW_ID",
		"WT_SESSION", "LC_TERMINAL", "LC_TERMINAL_VERSION",
	}
	paneEnvAssigned = []struct{ Key, Value string }{
		{"TERM_PROGRAM", "herdr-code"},
		{"PI_FORCE_IMAGE_PROTOCOL", "iterm2"},
	}
)

// withPaneTerminalEnv prefixes argv with env(1) so the launched program sees a
// terminal identity that matches what the pane can actually render.
func withPaneTerminalEnv(argv []string) []string {
	if len(argv) == 0 {
		return argv
	}
	envPath, err := exec.LookPath("env")
	if err != nil {
		return argv
	}
	wrapped := make([]string, 0, len(argv)+2*len(paneEnvInherited)+len(paneEnvAssigned)+1)
	wrapped = append(wrapped, envPath)
	for _, name := range paneEnvInherited {
		wrapped = append(wrapped, "-u", name)
	}
	for _, kv := range paneEnvAssigned {
		wrapped = append(wrapped, kv.Key+"="+kv.Value)
	}
	return append(wrapped, argv...)
}

func (s *Server) handleCreateTerminal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceID string            `json:"workspace_id"`
		Cwd         string            `json:"cwd"`
		Line        string            `json:"line"`
		Argv        []string          `json:"argv"`
		Name        string            `json:"name"`
		Keep        bool              `json:"keep"`
		AutoSpace   bool              `json:"auto_space"`
		Labels      map[string]string `json:"labels"`
		Cols        uint16            `json:"cols"`
		Rows        uint16            `json:"rows"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	cwd := expandTilde(strings.TrimSpace(body.Cwd))
	workspacePath := ""
	spaceID := ""
	if body.WorkspaceID != "" {
		if ws, err := s.workspaces.ResolveWorkspace(r.Context(), body.WorkspaceID); err == nil {
			workspacePath = ws.Path
			spaceID = ws.SpaceID
			if cwd == "" {
				cwd = ws.Path
			}
		}
	}
	if workspacePath == "" && cwd != "" {
		workspacePath = s.workspaces.WorkspacePathForCwd(r.Context(), cwd)
	}
	labels := body.Labels
	if workspacePath != "" {
		if labels == nil {
			labels = make(map[string]string, 1)
		}
		if _, ok := labels[workspace.WorkspaceLabel]; !ok {
			labels[workspace.WorkspaceLabel] = workspacePath
		}
	}
	if len(body.Argv) == 0 {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/zsh"
		}
		trimmed := strings.TrimSpace(body.Line)
		if trimmed == "" {
			body.Argv = []string{shell, "-l"}
		} else {
			base := filepath.Base(shell)
			if base == "zsh" || base == "bash" {
				body.Argv = []string{shell, "-lic", trimmed}
			} else {
				body.Argv = []string{shell, "-lc", trimmed}
			}
			body.Line = ""
		}
	}
	var size *hc.RunSize
	if body.Cols > 0 && body.Rows > 0 {
		size = &hc.RunSize{Cols: body.Cols, Rows: body.Rows}
	}
	res, err := s.hc.RunTerminal(r.Context(), hc.RunParams{
		Argv:   withPaneTerminalEnv(body.Argv),
		Line:   body.Line,
		Cwd:    cwd,
		Name:   body.Name,
		Keep:   body.Keep,
		Labels: labels,
		Size:   size,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	// A terminal created in a workspace that is an app space belongs in that space,
	// so both clients show the same terminals. Off the request path: the app needs a
	// round trip and the terminal is already usable. When auto_space is requested,
	// ensure/create the space synchronously so the caller receives space_id & workspace_id.
	resp := map[string]any{"terminal": res.Terminal}
	if spaceID != "" && res.Terminal.Address != "" {
		if body.AutoSpace && s.herdrApp.Available() {
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			err := s.herdrApp.Keep(ctx, spaceID, []string{res.Terminal.Address})
			cancel()
			if err != nil {
				log.Printf("show %s in Herdr space %s: %v", res.Terminal.Address, spaceID, err)
				resp["space_error"] = err.Error()
			} else {
				resp["space_id"] = spaceID
				resp["workspace_id"] = s.resolveSpaceWorkspaceID(r.Context(), spaceID)
			}
		} else {
			go s.keepInSpace(spaceID, res.Terminal.Address)
		}
	} else if spaceID == "" && body.AutoSpace && res.Terminal.Address != "" {
		if !s.herdrApp.Available() {
			resp["space_error"] = happ.ErrUnavailable.Error()
		} else {
			projectDir := workspacePath
			if projectDir == "" {
				projectDir = cwd
			}
			if projectDir == "" {
				projectDir = res.Terminal.Cwd
			}
			projectName := ""
			if projectDir != "" {
				base := filepath.Base(filepath.Clean(projectDir))
				if base != "" && base != "." && base != string(filepath.Separator) {
					projectName = base
				}
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			ensuredID, created, err := s.herdrApp.EnsureSpaceForTerminal(ctx, projectName, projectDir, res.Terminal.Address)
			cancel()
			if err != nil {
				log.Printf("auto-space for %s (%s): %v", res.Terminal.Address, projectDir, err)
				resp["space_error"] = err.Error()
			} else if ensuredID != "" {
				wsID := s.resolveSpaceWorkspaceID(r.Context(), ensuredID)
				resp["space_id"] = ensuredID
				resp["workspace_id"] = wsID
				resp["space_created"] = created
				s.hub.Broadcast(map[string]any{
					"type":         "herdr.space.adopted",
					"workspace_id": wsID,
					"space_id":     ensuredID,
					"timestamp":    time.Now().UnixMilli(),
				})
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) resolveSpaceWorkspaceID(ctx context.Context, spaceID string) string {
	if list, err := s.workspaces.List(ctx, workspace.ListOptions{}); err == nil {
		for _, ws := range list {
			if ws.SpaceID == spaceID {
				return ws.ID
			}
		}
	}
	return workspace.SpaceRowID(spaceID)
}

func (s *Server) handleMoveTerminalToSpace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, errors.New("terminal id is required"))
		return
	}
	var body struct {
		SpaceID     string `json:"space_id"`
		WorkspaceID string `json:"workspace_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	targetSpaceID := strings.TrimSpace(body.SpaceID)
	if targetSpaceID == "" && strings.TrimSpace(body.WorkspaceID) != "" {
		if ws, err := s.workspaces.ResolveWorkspace(r.Context(), strings.TrimSpace(body.WorkspaceID)); err == nil {
			targetSpaceID = ws.SpaceID
		}
	}
	if targetSpaceID == "" {
		writeJSONError(w, http.StatusBadRequest, errors.New("space_id is required"))
		return
	}
	if !s.herdrApp.Available() {
		writeJSONError(w, http.StatusNotImplemented, happ.ErrUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	targetFolder, err := s.herdrApp.MoveTerminal(ctx, targetSpaceID, id)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	if targetFolder != "" {
		_ = s.hc.SetLabels(r.Context(), id, map[string]string{workspace.WorkspaceLabel: targetFolder})
	}
	wsID := s.resolveSpaceWorkspaceID(r.Context(), targetSpaceID)
	s.hub.Broadcast(map[string]any{
		"type":         "herdr.space.adopted",
		"workspace_id": wsID,
		"space_id":     targetSpaceID,
		"timestamp":    time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"terminal":     id,
		"space_id":     targetSpaceID,
		"workspace_id": wsID,
	})
}

// keepInSpace shows a terminal in an existing Herdr app space. The app writes the
// labels, so herdr-core emits a labels event and every client refreshes from it.
func (s *Server) keepInSpace(spaceID, address string) {
	if !s.herdrApp.Available() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.herdrApp.Keep(ctx, spaceID, []string{address}); err != nil {
		log.Printf("show %s in Herdr space %s: %v", address, spaceID, err)
	}
}

func (s *Server) handleSendTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Text  string `json:"text"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.hc.SendText(r.Context(), hc.SendParams{
		Terminal: id,
		Text:     body.Text,
		Force:    body.Force,
	}); err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleKeysTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Keys []string `json:"keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.hc.SendKeys(r.Context(), hc.KeysParams{
		Terminal: id,
		Keys:     body.Keys,
	}); err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleInterruptTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.hc.InterruptTerminal(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleKillTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.hc.KillTerminal(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleCreateSpace makes a Herdr space: a name (optional — the app derives one from
// the folder) and the directory its first terminal starts in.
func (s *Server) handleCreateSpace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		Folder string `json:"folder"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	folder := strings.TrimSpace(body.Folder)
	if folder == "" {
		writeJSONError(w, http.StatusBadRequest, errors.New("folder is required"))
		return
	}
	if folder == "~" || strings.HasPrefix(folder, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			folder = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(folder, "~"), "/"))
		}
	}
	abs, err := filepath.Abs(folder)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		writeJSONError(w, http.StatusBadRequest, errors.New("folder does not exist: "+abs))
		return
	}
	if !s.herdrApp.Available() {
		writeJSONError(w, http.StatusNotImplemented, happ.ErrUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	spaceID, err := s.herdrApp.Create(ctx, strings.TrimSpace(body.Name), abs)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"space_id": spaceID,
		"name":     strings.TrimSpace(body.Name),
		"folder":   abs,
	})
}

func (s *Server) handleRenameSpace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, errors.New("space id is required"))
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if !s.herdrApp.Available() {
		writeJSONError(w, http.StatusNotImplemented, happ.ErrUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	name := strings.TrimSpace(body.Name)
	if err := s.herdrApp.Rename(ctx, id, name); err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	s.hub.Broadcast(map[string]any{
		"type":      "herdr.space.renamed",
		"space_id":  id,
		"name":      name,
		"timestamp": time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "space_id": id, "name": name})
}

func (s *Server) handleHerdrSpaces(w http.ResponseWriter, r *http.Request) {
	var spaces json.RawMessage = json.RawMessage(`[]`)
	if raw, err := s.hc.DocGet(r.Context(), "herdr-app"); err == nil && len(raw) > 0 {
		var doc struct {
			Spaces json.RawMessage `json:"spaces"`
		}
		if json.Unmarshal(raw, &doc) == nil && len(doc.Spaces) > 0 {
			spaces = doc.Spaces
		}
	}

	colors := map[string]string{}
	if home, err := os.UserHomeDir(); err == nil {
		sharedPath := filepath.Join(home, ".config", "herdr-app", "shared.json")
		if b, err := os.ReadFile(sharedPath); err == nil {
			var shared struct {
				SpaceColors map[string]string `json:"space.colors"`
			}
			if json.Unmarshal(b, &shared) == nil && shared.SpaceColors != nil {
				colors = shared.SpaceColors
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"spaces": spaces,
		"colors": colors,
	})
}

func (s *Server) handleLabelTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Labels map[string]string `json:"labels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.hc.SetLabels(r.Context(), id, body.Labels); err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRemoveTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.hc.RemoveTerminal(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error()})
}

func expandTilde(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// ListenAndServe starts the HTTP server on a local TCP address.
func (s *Server) ListenAndServe(ctx context.Context) (net.Listener, error) {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return nil, err
	}
	go func() {
		s.EnsureHCDaemonIfInstalled(ctx)
		s.StartHCEventPump(ctx)
	}()
	return ln, nil
}
