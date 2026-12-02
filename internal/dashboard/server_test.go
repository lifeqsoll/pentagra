package dashboard

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"penta/internal/storage"
)

const dashboardTestHost = "127.0.0.1:43127"

func newTestServer(t *testing.T) (*Server, *storage.Store) {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("storage.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server, err := NewServer(store, dashboardTestHost)
	if err != nil {
		t.Fatalf("NewServer(): %v", err)
	}
	return server, store
}

func apiRequest(server *Server, method, path, host, origin string, body []byte, cookie *http.Cookie, csrf string, extraHeaders ...map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://"+host+path, bytes.NewReader(body))
	request.Host = host
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		request.Header.Set("Authorization", "Bearer "+cookie.Value)
	}
	if csrf != "" {
		request.Header.Set("X-CSRF-Token", csrf)
	}
	for _, headers := range extraHeaders {
		for name, value := range headers {
			request.Header.Set(name, value)
		}
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

func TestDashboardAttachmentAPIUploadsRedactedTextAndDeletesWithConfirmation(t *testing.T) {
	server, _ := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session.Session}
	created := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Attachment API"}`), cookie, session.CSRF)
	if created.Code != http.StatusCreated {
		t.Fatalf("note creation status = %d: %s", created.Code, created.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(created.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("created note is invalid: %s (%v)", created.Body.String(), err)
	}
	filename := "evidence.md"
	content := []byte("token=very-secret-value\nEvidence\n")
	upload := apiRequest(server, http.MethodPost, "/api/notes/"+note.ID+"/attachments", dashboardTestHost, origin, content, cookie, session.CSRF, map[string]string{"Content-Type": "application/octet-stream", "X-File-Name": filename})
	if upload.Code != http.StatusCreated {
		t.Fatalf("attachment upload status = %d: %s", upload.Code, upload.Body.String())
	}
	var attachment storage.DashboardAttachmentInfo
	if err := json.Unmarshal(upload.Body.Bytes(), &attachment); err != nil || attachment.ID == "" {
		t.Fatalf("created attachment is invalid: %s (%v)", upload.Body.String(), err)
	}
	download := apiRequest(server, http.MethodGet, "/api/notes/"+note.ID+"/attachments/"+attachment.ID, dashboardTestHost, origin, nil, cookie, "")
	if download.Code != http.StatusOK || strings.Contains(download.Body.String(), "very-secret-value") || !strings.Contains(download.Body.String(), "[REDACTED]") {
		t.Fatalf("attachment download was not redacted: status=%d body=%q", download.Code, download.Body.String())
	}
	if !strings.Contains(download.Header().Get("Content-Disposition"), filename) {
		t.Fatalf("attachment download did not set a safe filename: %q", download.Header().Get("Content-Disposition"))
	}
	deleteBody := []byte(`{"confirm":true}`)
	deleted := apiRequest(server, http.MethodDelete, "/api/notes/"+note.ID+"/attachments/"+attachment.ID, dashboardTestHost, origin, deleteBody, cookie, session.CSRF)
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("attachment delete status = %d: %s", deleted.Code, deleted.Body.String())
	}
}

func TestDashboardRequiresSessionAndRejectsHostHeaderInjection(t *testing.T) {
	server, _ := newTestServer(t)
	unauthorized := apiRequest(server, http.MethodGet, "/api/overview", dashboardTestHost, "", nil, nil, "")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated overview status = %d, want 401", unauthorized.Code)
	}
	wrongHost := apiRequest(server, http.MethodGet, "/api/overview", "attacker.example", "", nil, nil, "")
	if wrongHost.Code != http.StatusMisdirectedRequest {
		t.Fatalf("wrong Host status = %d, want 421", wrongHost.Code)
	}
	root := apiRequest(server, http.MethodGet, "/", dashboardTestHost, "", nil, nil, "")
	if root.Code != http.StatusOK || !strings.Contains(root.Body.String(), "PENTAGRA") {
		t.Fatalf("dashboard root did not serve embedded UI: status=%d body=%q", root.Code, root.Body.String())
	}
	for _, header := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy", "X-Frame-Options"} {
		if root.Header().Get(header) == "" {
			t.Errorf("security response header %q is missing", header)
		}
	}
	if strings.Contains(root.Body.String(), "https://") || strings.Contains(root.Body.String(), "http://") {
		t.Fatal("dashboard HTML must not load external resources")
	}
}

func TestDashboardCapabilityBootstrapSessionAndCSRF(t *testing.T) {
	server, store := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	if cookies := bootstrap.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("bootstrap must not issue a host-wide cookie: %#v", cookies)
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	credential := &http.Cookie{Value: session.Session}
	cookieOnlyRequest := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	cookieOnlyRequest.Host = dashboardTestHost
	cookieOnlyRequest.Header.Set("Origin", origin)
	cookieOnlyRequest.AddCookie(&http.Cookie{Name: "penta_session", Value: session.Session})
	cookieOnlyResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(cookieOnlyResponse, cookieOnlyRequest)
	if cookieOnlyResponse.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only session status = %d, want 401", cookieOnlyResponse.Code)
	}
	reused := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if reused.Code != http.StatusUnauthorized {
		t.Fatalf("reused bootstrap token status = %d, want 401", reused.Code)
	}
	noCSRF := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"No CSRF"}`), credential, "")
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("note save without CSRF status = %d, want 403", noCSRF.Code)
	}
	badOrigin := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, "http://attacker.example", []byte(`{"title":"Bad origin"}`), credential, session.CSRF)
	if badOrigin.Code != http.StatusForbidden {
		t.Fatalf("note save with bad Origin status = %d, want 403", badOrigin.Code)
	}
	saved := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Authorized note","content":"Local note","tags":["test"]}`), credential, session.CSRF)
	if saved.Code != http.StatusCreated {
		t.Fatalf("note save status = %d: %s", saved.Code, saved.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(saved.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("note was not persisted: %s (%v)", saved.Body.String(), err)
	}
	stored, err := store.GetDashboardNote(t.Context(), note.ID)
	if err != nil || stored.Title != "Authorized note" {
		t.Fatalf("stored note = %+v, %v", stored, err)
	}
}

func TestDashboardBootstrapDoesNotIssueHostWideSessionCookie(t *testing.T) {
	server, _ := newTestServer(t)
	origin := "http://" + dashboardTestHost
	body, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	response := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, body, nil, "")
	if response.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", response.Code, response.Body.String())
	}
	if cookies := response.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("bootstrap issued ambient cookies shared across loopback ports: %#v", cookies)
	}
	var session map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil || session["session"] == "" || session["csrf"] == "" {
		t.Fatalf("bootstrap did not return an origin-bound session credential and CSRF token: %s (%v)", response.Body.String(), err)
	}
}

func TestDashboardBootstrapRejectsCrossOriginAndWrongHost(t *testing.T) {
	server, _ := newTestServer(t)
	body, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	for _, test := range []struct {
		name   string
		host   string
		origin string
	}{
		{name: "wrong host", host: "localhost:43127", origin: "http://localhost:43127"},
		{name: "wrong origin", host: dashboardTestHost, origin: "http://localhost:43127"},
		{name: "missing origin", host: dashboardTestHost},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := apiRequest(server, http.MethodPost, "/api/session", test.host, test.origin, body, nil, "")
			if response.Code != http.StatusForbidden && response.Code != http.StatusMisdirectedRequest {
				t.Fatalf("bootstrap status = %d, want forbidden host/origin", response.Code)
			}
		})
	}
}

func TestDashboardNoteUpdateRoutePersistsExistingNote(t *testing.T) {
	server, store := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session.Session}
	created := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Original","content":"Before"}`), cookie, session.CSRF)
	if created.Code != http.StatusCreated {
		t.Fatalf("note creation status = %d: %s", created.Code, created.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(created.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("created note is invalid: %s (%v)", created.Body.String(), err)
	}
	updated := apiRequest(server, http.MethodPut, "/api/notes/"+note.ID, dashboardTestHost, origin, []byte(`{"title":"Updated","content":"After"}`), cookie, session.CSRF)
	if updated.Code != http.StatusOK {
		t.Fatalf("note update status = %d: %s", updated.Code, updated.Body.String())
	}
	stored, err := store.GetDashboardNote(t.Context(), note.ID)
	if err != nil || stored.Title != "Updated" || stored.Content != "After" {
		t.Fatalf("updated note = %+v, %v", stored, err)
	}
}

func TestDashboardNoteDeleteRequiresConfirmation(t *testing.T) {
	server, _ := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session.Session}
	created := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Delete me"}`), cookie, session.CSRF)
	if created.Code != http.StatusCreated {
		t.Fatalf("note creation status = %d: %s", created.Code, created.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(created.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("created note is invalid: %s (%v)", created.Body.String(), err)
	}
	path := "/api/notes/" + note.ID
	withoutConfirmation := apiRequest(server, http.MethodDelete, path, dashboardTestHost, origin, []byte(`{"confirm":false}`), cookie, session.CSRF)
	if withoutConfirmation.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed deletion status = %d, want 400", withoutConfirmation.Code)
	}
	deleted := apiRequest(server, http.MethodDelete, path, dashboardTestHost, origin, []byte(`{"confirm":true}`), cookie, session.CSRF)
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("confirmed deletion status = %d: %s", deleted.Code, deleted.Body.String())
	}
	missing := apiRequest(server, http.MethodGet, path, dashboardTestHost, origin, nil, cookie, "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("deleted note lookup status = %d, want 404", missing.Code)
	}
}

func TestNotesExportReportsDatabaseFailureAsServerError(t *testing.T) {
	server, store := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session map[string]string
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session["session"] == "" {
		t.Fatalf("bootstrap returned no session credential: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session["session"]}
	if err := store.Close(); err != nil {
		t.Fatalf("close storage: %v", err)
	}
	response := apiRequest(server, http.MethodGet, "/api/notes/export?format=obsidian", dashboardTestHost, origin, nil, cookie, "")
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("notes export database failure status = %d, want 500: %s", response.Code, response.Body.String())
	}
}
