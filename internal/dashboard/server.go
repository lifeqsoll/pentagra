package dashboard

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"penta/internal/storage"
)

const maxNoteRequest = 300 << 10

type Server struct {
	store         *storage.Store
	host          string
	origin        string
	bootstrap     string
	session       string
	csrf          string
	bootstrapUsed atomic.Bool
	mux           http.Handler
}

func NewServer(store *storage.Store, host string) (*Server, error) {
	if store == nil {
		return nil, errors.New("dashboard requires a storage database")
	}
	name, portText, err := net.SplitHostPort(host)
	if err != nil || name != "127.0.0.1" {
		return nil, errors.New("dashboard Host must be an IPv4 loopback address with a port")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("dashboard port must be between 1 and 65535")
	}
	bootstrap, err := randomToken(32)
	if err != nil {
		return nil, fmt.Errorf("create dashboard capability: %w", err)
	}
	session, err := randomToken(32)
	if err != nil {
		return nil, fmt.Errorf("create dashboard session: %w", err)
	}
	csrf, err := randomToken(32)
	if err != nil {
		return nil, fmt.Errorf("create dashboard CSRF token: %w", err)
	}
	result := &Server{store: store, host: host, origin: "http://" + host, bootstrap: bootstrap, session: session, csrf: csrf}
	result.mux = result.routes()
	return result, nil
}

func (server *Server) BootstrapToken() string { return server.bootstrap }

func (server *Server) Handler() http.Handler {
	return server.secureHeaders(server.hostOnly(server.mux))
}

func (server *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", server.serveIndex)
	mux.HandleFunc("GET /app.js", server.serveAsset("web/dist/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /style.css", server.serveAsset("web/dist/style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /api/session", server.auth(false, server.handleGetSession))
	mux.HandleFunc("POST /api/session", server.handleBootstrap)
	mux.HandleFunc("GET /api/overview", server.auth(false, server.handleOverview))
	mux.HandleFunc("GET /api/graph", server.auth(false, server.handleGraph))
	mux.HandleFunc("GET /api/scans", server.auth(false, server.handleScans))
	mux.HandleFunc("GET /api/scans/{id}/execution", server.auth(false, server.handleScanExecution))
	mux.HandleFunc("GET /api/reports", server.auth(false, server.handleReports))
	mux.HandleFunc("GET /api/reports/compare", server.auth(false, server.handleCompareReports))
	mux.HandleFunc("GET /api/reports/{id}/export", server.auth(false, server.handleReportExport))
	mux.HandleFunc("GET /api/findings/{id}/history", server.auth(false, server.handleFindingHistory))
	mux.HandleFunc("GET /api/timeline", server.auth(false, server.handleTimeline))
	mux.HandleFunc("GET /api/evidence/{id}", server.auth(false, server.handleEvidence))
	mux.HandleFunc("GET /api/notes", server.auth(false, server.handleNotes))
	mux.HandleFunc("GET /api/notes/export", server.auth(false, server.handleNotesExport))
	mux.HandleFunc("POST /api/notes", server.auth(true, server.handleCreateNote))
	mux.HandleFunc("GET /api/notes/{id}", server.auth(false, server.handleGetNote))
	mux.HandleFunc("PUT /api/notes/{id}", server.auth(true, server.handleUpdateNote))
	mux.HandleFunc("DELETE /api/notes/{id}", server.auth(true, server.handleDeleteNote))
	mux.HandleFunc("GET /api/notes/{id}/history", server.auth(false, server.handleNoteHistory))
	mux.HandleFunc("POST /api/notes/{id}/attachments", server.auth(true, server.handleCreateAttachment))
	mux.HandleFunc("GET /api/notes/{id}/attachments/{attachmentID}", server.auth(false, server.handleGetAttachment))
	mux.HandleFunc("DELETE /api/notes/{id}/attachments/{attachmentID}", server.auth(true, server.handleDeleteAttachment))
	mux.HandleFunc("GET /api/export", server.auth(false, server.handleExport))
	return mux
}

func (server *Server) secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		header := response.Header()
		header.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		header.Set("Cache-Control", "no-store")
		next.ServeHTTP(response, request)
	})
}

func (server *Server) hostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Host != server.host {
			writeError(response, http.StatusMisdirectedRequest, "Request Host does not match the local dashboard address")
			return
		}
		next.ServeHTTP(response, request)
	})
}

func (server *Server) auth(mutating bool, next http.HandlerFunc) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		scheme, token, ok := strings.Cut(request.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" ||
			strings.TrimSpace(token) != token || subtle.ConstantTimeCompare([]byte(token), []byte(server.session)) != 1 {
			writeError(response, http.StatusUnauthorized, "Dashboard session is required")
			return
		}
		if mutating {
			if request.Header.Get("Origin") != server.origin || subtle.ConstantTimeCompare([]byte(request.Header.Get("X-CSRF-Token")), []byte(server.csrf)) != 1 {
				writeError(response, http.StatusForbidden, "Request Origin or CSRF token is invalid")
				return
			}
		} else if origin := request.Header.Get("Origin"); origin != "" && origin != server.origin {
			writeError(response, http.StatusForbidden, "Request Origin is invalid")
			return
		}
		next(response, request)
	}
}

func (server *Server) handleBootstrap(response http.ResponseWriter, request *http.Request) {
	if request.Header.Get("Origin") != server.origin {
		writeError(response, http.StatusForbidden, "Request Origin is invalid")
		return
	}
	if !isJSONContentType(request.Header.Get("Content-Type")) {
		writeError(response, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var input struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(response, request, 4096, &input); err != nil {
		writeError(response, http.StatusBadRequest, "Dashboard bootstrap request is invalid")
		return
	}
	if subtle.ConstantTimeCompare([]byte(input.Token), []byte(server.bootstrap)) != 1 || !server.bootstrapUsed.CompareAndSwap(false, true) {
		writeError(response, http.StatusUnauthorized, "Dashboard capability is invalid or already used")
		return
	}
	writeJSON(response, http.StatusOK, map[string]string{"session": server.session, "csrf": server.csrf})
}

func (server *Server) handleGetSession(response http.ResponseWriter, _ *http.Request) {
	writeJSON(response, http.StatusOK, map[string]string{"csrf": server.csrf})
}

func (server *Server) serveIndex(response http.ResponseWriter, request *http.Request) {
	if request.URL.Path != "/" {
		http.NotFound(response, request)
		return
	}
	server.serveAsset("web/dist/index.html", "text/html; charset=utf-8")(response, request)
}

func (server *Server) serveAsset(path, contentType string) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		data, err := assets.ReadFile(path)
		if err != nil {
			http.Error(response, "Dashboard asset is unavailable", http.StatusInternalServerError)
			return
		}
		response.Header().Set("Content-Type", contentType)
		response.Header().Set("Content-Length", strconv.Itoa(len(data)))
		response.WriteHeader(http.StatusOK)
		_, _ = response.Write(data)
	}
}

func (server *Server) handleOverview(response http.ResponseWriter, request *http.Request) {
	result, err := server.store.GetDashboardOverview(request.Context())
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Unable to read dashboard overview")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleGraph(response http.ResponseWriter, request *http.Request) {
	query := storage.GraphQuery{Limit: 20000}
	query.Search = request.URL.Query().Get("search")
	if limit := request.URL.Query().Get("limit"); limit != "" {
		parsed, err := strconv.Atoi(limit)
		if err != nil {
			writeError(response, http.StatusBadRequest, "Graph limit must be an integer")
			return
		}
		query.Limit = parsed
	}
	if offset := request.URL.Query().Get("offset"); offset != "" {
		parsed, err := strconv.Atoi(offset)
		if err != nil {
			writeError(response, http.StatusBadRequest, "Graph offset must be an integer")
			return
		}
		query.Offset = parsed
	}
	query.Types = request.URL.Query()["types"]
	result, err := server.store.GetDashboardGraph(request.Context(), query)
	if err != nil {
		writeError(response, http.StatusBadRequest, "Graph query is invalid or unavailable")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleScans(response http.ResponseWriter, request *http.Request) {
	limit := 20
	if value := request.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			writeError(response, http.StatusBadRequest, "Scan limit must be an integer")
			return
		}
		limit = parsed
	}
	result, err := server.store.ListDashboardScans(request.Context(), limit)
	if err != nil {
		writeError(response, http.StatusBadRequest, "Scan history query is invalid or unavailable")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleTimeline(response http.ResponseWriter, request *http.Request) {
	limit := 200
	if value := request.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			writeError(response, http.StatusBadRequest, "Timeline limit must be an integer")
			return
		}
		limit = parsed
	}
	result, err := server.store.ListDashboardTimeline(request.Context(), limit)
	if err != nil {
		writeError(response, http.StatusBadRequest, "Timeline query is invalid or unavailable")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleEvidence(response http.ResponseWriter, request *http.Request) {
	result, err := server.store.GetDashboardEvidence(request.Context(), request.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Evidence record was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusBadRequest, "Evidence identifier is invalid")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleFindingHistory(response http.ResponseWriter, request *http.Request) {
	result, err := server.store.GetFindingHistoryByID(request.Context(), request.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Finding history was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusBadRequest, "Finding identifier is invalid")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleNotes(response http.ResponseWriter, request *http.Request) {
	limit := 50
	if value := request.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			writeError(response, http.StatusBadRequest, "Note limit must be an integer")
			return
		}
		limit = parsed
	}
	result, err := server.store.ListDashboardNotes(request.Context(), request.URL.Query().Get("search"), limit)
	if err != nil {
		writeError(response, http.StatusBadRequest, "Note search is invalid")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleNotesExport(response http.ResponseWriter, request *http.Request) {
	if format := request.URL.Query().Get("format"); format != "obsidian" && format != "markdown" {
		writeError(response, http.StatusBadRequest, "Note export format must be obsidian or markdown")
		return
	}
	notes, err := server.store.ListDashboardNotesForExport(request.Context())
	if err != nil {
		if errors.Is(err, storage.ErrDashboardNoteExportLimit) {
			writeError(response, http.StatusRequestEntityTooLarge, "Note archive exceeds the local export limits")
		} else {
			writeError(response, http.StatusInternalServerError, "Unable to read notes for export")
		}
		return
	}
	data, err := exportNotesZip(notes)
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Unable to build the Markdown notes archive")
		return
	}
	response.Header().Set("Content-Type", "application/zip")
	response.Header().Set("Content-Disposition", `attachment; filename="pentagra-notes.zip"`)
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write(data)
}

func (server *Server) handleCreateNote(response http.ResponseWriter, request *http.Request) {
	var input storage.DashboardNote
	if !isJSONContentType(request.Header.Get("Content-Type")) || decodeJSON(response, request, maxNoteRequest, &input) != nil {
		writeError(response, http.StatusBadRequest, "Note payload must be valid JSON")
		return
	}
	if input.ID != "" {
		writeError(response, http.StatusBadRequest, "New note must not include an ID")
		return
	}
	result, err := server.store.SaveDashboardNote(request.Context(), input)
	if err != nil {
		writeError(response, http.StatusBadRequest, "Note title, content, or tags are invalid")
		return
	}
	writeJSON(response, http.StatusCreated, result)
}

func (server *Server) handleGetNote(response http.ResponseWriter, request *http.Request) {
	result, err := server.store.GetDashboardNote(request.Context(), request.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Note was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusBadRequest, "Note identifier is invalid")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleUpdateNote(response http.ResponseWriter, request *http.Request) {
	if _, err := server.store.GetDashboardNote(request.Context(), request.PathValue("id")); errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Note was not found")
		return
	} else if err != nil {
		writeError(response, http.StatusBadRequest, "Note identifier is invalid")
		return
	}
	var input storage.DashboardNote
	if !isJSONContentType(request.Header.Get("Content-Type")) || decodeJSON(response, request, maxNoteRequest, &input) != nil {
		writeError(response, http.StatusBadRequest, "Note payload must be valid JSON")
		return
	}
	if input.ID != "" && input.ID != request.PathValue("id") {
		writeError(response, http.StatusBadRequest, "Note ID does not match request path")
		return
	}
	input.ID = request.PathValue("id")
	result, err := server.store.SaveDashboardNote(request.Context(), input)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(response, http.StatusNotFound, "Note was not found")
			return
		}
		writeError(response, http.StatusBadRequest, "Note title, content, or tags are invalid")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleDeleteNote(response http.ResponseWriter, request *http.Request) {
	var input struct {
		Confirm bool `json:"confirm"`
	}
	if !isJSONContentType(request.Header.Get("Content-Type")) || decodeJSON(response, request, 1024, &input) != nil || !input.Confirm {
		writeError(response, http.StatusBadRequest, "Deleting a note requires confirm=true")
		return
	}
	if err := server.store.DeleteDashboardNote(request.Context(), request.PathValue("id")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(response, http.StatusNotFound, "Note was not found")
		} else {
			writeError(response, http.StatusBadRequest, "Note identifier is invalid")
		}
		return
	}
	response.WriteHeader(http.StatusNoContent)
}

func (server *Server) handleNoteHistory(response http.ResponseWriter, request *http.Request) {
	if _, err := server.store.GetDashboardNote(request.Context(), request.PathValue("id")); errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Note was not found")
		return
	} else if err != nil {
		writeError(response, http.StatusBadRequest, "Note identifier is invalid")
		return
	}
	result, err := server.store.GetDashboardNoteHistory(request.Context(), request.PathValue("id"))
	if err != nil {
		writeError(response, http.StatusBadRequest, "Note history is unavailable")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleCreateAttachment(response http.ResponseWriter, request *http.Request) {
	filename, err := url.QueryUnescape(request.Header.Get("X-File-Name"))
	if err != nil || filename == "" {
		writeError(response, http.StatusBadRequest, "X-File-Name must contain a URL-encoded filename")
		return
	}
	content, err := io.ReadAll(io.LimitReader(request.Body, storage.MaxDashboardAttachmentBytes+1))
	if err != nil {
		writeError(response, http.StatusBadRequest, "Attachment request could not be read")
		return
	}
	if len(content) > storage.MaxDashboardAttachmentBytes {
		writeError(response, http.StatusRequestEntityTooLarge, "Attachment exceeds the 5 MiB limit")
		return
	}
	result, err := server.store.SaveDashboardAttachment(request.Context(), request.PathValue("id"), filename, content)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Note was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusBadRequest, "Attachment filename, type, or content is invalid")
		return
	}
	writeJSON(response, http.StatusCreated, result)
}

func (server *Server) handleGetAttachment(response http.ResponseWriter, request *http.Request) {
	result, err := server.store.GetDashboardAttachment(request.Context(), request.PathValue("id"), request.PathValue("attachmentID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Attachment was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusBadRequest, "Attachment identifier is invalid")
		return
	}
	response.Header().Set("Content-Type", result.ContentType)
	response.Header().Set("Content-Length", strconv.Itoa(len(result.Content)))
	response.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": result.Filename}))
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write(result.Content)
}

func (server *Server) handleDeleteAttachment(response http.ResponseWriter, request *http.Request) {
	var input struct {
		Confirm bool `json:"confirm"`
	}
	if !isJSONContentType(request.Header.Get("Content-Type")) || decodeJSON(response, request, 1024, &input) != nil || !input.Confirm {
		writeError(response, http.StatusBadRequest, "Deleting an attachment requires confirm=true")
		return
	}
	if err := server.store.DeleteDashboardAttachment(request.Context(), request.PathValue("id"), request.PathValue("attachmentID")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(response, http.StatusNotFound, "Attachment was not found")
		} else {
			writeError(response, http.StatusBadRequest, "Attachment identifier is invalid")
		}
		return
	}
	response.WriteHeader(http.StatusNoContent)
}

func (server *Server) handleExport(response http.ResponseWriter, request *http.Request) {
	format := strings.ToLower(request.URL.Query().Get("format"))
	if err := server.store.ValidateGraphIntegrity(request.Context()); err != nil {
		writeError(response, http.StatusConflict, "Graph integrity validation failed; export was not created")
		return
	}
	graph, err := server.store.GetDashboardGraph(request.Context(), storage.GraphQuery{Limit: 50000})
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Unable to read graph for export")
		return
	}
	if graph.More {
		writeError(response, http.StatusRequestEntityTooLarge, "Graph exceeds the 50,000 node export limit; filter the graph first")
		return
	}
	data, contentType, extension, err := exportGraph(graph, format)
	if err != nil {
		writeError(response, http.StatusBadRequest, "Export format must be json, graphml, csv, mermaid, or dot")
		return
	}
	response.Header().Set("Content-Type", contentType)
	response.Header().Set("Content-Disposition", "attachment; filename=\"pentagra-graph."+extension+"\"")
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write(data)
}

func decodeJSON(response http.ResponseWriter, request *http.Request, maxBytes int64, destination any) error {
	request.Body = http.MaxBytesReader(response, request.Body, maxBytes)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request must contain exactly one JSON value")
		}
		return err
	}
	return nil
}

func isJSONContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && mediaType == "application/json"
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	response.Header().Set("Content-Type", "application/json; charset=utf-8")
	response.WriteHeader(status)
	_ = json.NewEncoder(response).Encode(value)
}

func writeError(response http.ResponseWriter, status int, message string) {
	writeJSON(response, status, map[string]string{"error": message})
}

func randomToken(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

type RunningServer struct {
	HTTP       *http.Server
	Listener   net.Listener
	Done       <-chan error
	Token      string
	Dashboard  *Server
	serverDone chan error
}

func Start(store *storage.Store, bind string, port int) (*RunningServer, error) {
	if bind != "127.0.0.1" {
		return nil, errors.New("dashboard only supports binding to 127.0.0.1")
	}
	if port < 0 || port > 65535 {
		return nil, errors.New("dashboard port must be between 0 and 65535")
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("listen for local dashboard: %w", err)
	}
	dashboard, err := NewServer(store, listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	httpServer := &http.Server{Handler: dashboard.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 1)
	running := &RunningServer{HTTP: httpServer, Listener: listener, Done: done, Token: dashboard.BootstrapToken(), Dashboard: dashboard, serverDone: done}
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		done <- err
		close(done)
	}()
	return running, nil
}

func (running *RunningServer) URL(view string) string {
	values := url.Values{}
	values.Set("view", view)
	return "http://" + running.Listener.Addr().String() + "/?" + values.Encode() + "#token=" + url.QueryEscape(running.Token)
}

func (running *RunningServer) Close(ctx context.Context) error {
	if running == nil || running.HTTP == nil {
		return nil
	}
	return running.HTTP.Shutdown(ctx)
}
