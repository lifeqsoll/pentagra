package webdiscovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"penta/internal/authprofile"
	"penta/internal/report"
	"penta/internal/requestgate"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestAdapterDiscoversScopedGETRoutesAndFormsWithoutSubmittingForms(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		if r.Method != http.MethodGet {
			t.Errorf("request method = %q, want GET only", r.Method)
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<a href="/about?record=17&amp;token=private-token-value">About</a><a href="/logout?next=home">logout</a><a href="/orders/42">order</a><a href="/settings?action=delete&amp;token=private-token-value">settings</a><a href="https://outside.invalid/private">outside</a><form action="/submit" method="post"><input name="email" type="email" required value="private-form-value"><select name="role"><option value="admin">Admin</option></select><textarea name="note">private-body</textarea></form>`)
		case "/about":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<a href="/">Home</a>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	result := (Adapter{MaxPages: 10, MaxDepth: 2}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "external-origin") {
		t.Fatalf("Run status = %s, reason=%q; external origin must be visibly skipped", result.Status, result.Reason)
	}
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	mu.Unlock()
	if strings.Join(gotRequests, ",") != "GET /,GET /about" {
		t.Fatalf("requests = %v; form POST and outside origin must never be requested", gotRequests)
	}
	if len(result.Assets) < 6 {
		t.Fatalf("assets = %#v; want discovered routes and the form inventory", result.Assets)
	}
	encoded := fmt.Sprintf("%#v", result.Assets) + fmt.Sprintf("%#v", result.Evidence)
	for _, secret := range []string{"private-token-value", "private-form-value", "private-body", `value:"admin"`} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("response/query value leaked into discovery result: %s", secret)
		}
	}
	if !strings.Contains(encoded, "record") || !strings.Contains(encoded, "sensitive-parameter") || !strings.Contains(encoded, "/submit") || !strings.Contains(encoded, "/orders/{id}") || !strings.Contains(encoded, "/settings") || !strings.Contains(encoded, `Name:"email"`) || !strings.Contains(encoded, `Name:"role"`) || !strings.Contains(encoded, `Name:"note"`) {
		t.Fatalf("route/query/form metadata missing from discovery result: %s", encoded)
	}
	skippedStateful := false
	for _, check := range result.Checks {
		if check.Status == report.CheckSkipped && strings.Contains(check.SkipReason, "state-changing or object-specific GET route or parameter") {
			skippedStateful = true
		}
	}
	if !skippedStateful {
		t.Fatalf("state-changing-looking GET routes were not reported as skipped: %#v", result.Checks)
	}
	for _, asset := range result.Assets {
		if asset.Type == "web_endpoint" && asset.ID == "" {
			t.Fatal("discovered endpoint has no stable ID")
		}
	}
}

func TestAuthenticatedObservationUsesActorCredentialsAndSharedRequestGate(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer fixture-user-a-token" {
			t.Errorf("request = %s authorization=%q, want authenticated GET", r.Method, r.Header.Get("Authorization"))
		}
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<a href="/orders">Orders</a>`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"private-body":"must not be persisted"}`)
	}))
	defer server.Close()

	profile, err := authprofile.Parse(strings.NewReader(fmt.Sprintf(`
version: 1
id: fixture-accounts
origin: %s
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
`, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	task := discoveryTask(t, server.URL)
	task.ID = "authenticated-web-observation-user-a-fixture"
	task.ModuleID = authenticatedObservationModuleID
	task.ProfileID = "blackbox-full"
	task.AuthProfileID = profile.ID
	task.Action = scope.ActionAuthenticated
	task.AuthActorID = "user_a"
	task.AuthActorRole = "user"
	task.AuthActorType = "bearer-env"
	task.AuthorizedScope.Policy.AuthenticatedAudit = true
	gate := &countingGate{}
	ctx := requestgate.With(context.Background(), gate)
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(name string) (string, bool) {
		return "fixture-user-a-token", name == "PENTA_USER_A_TOKEN"
	}}).Run(ctx, task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run status=%s reason=%q", result.Status, result.Reason)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 || gate.calls != len(requests) {
		t.Fatalf("requests=%v shared gate calls=%d; each GET must consume one shared slot", requests, gate.calls)
	}
	if strings.Contains(fmt.Sprintf("%#v", result), "fixture-user-a-token") || strings.Contains(fmt.Sprintf("%#v", result), "private-body") {
		t.Fatalf("credential or response body was persisted in module result: %#v", result)
	}
	if len(result.Assets) != 2 {
		t.Fatalf("authenticated route assets = %#v, want root and orders", result.Assets)
	}
	for _, asset := range result.Assets {
		if asset.Metadata["actor_id"] != "user_a" || !strings.Contains(asset.Name, "Actor user_a") {
			t.Fatalf("authenticated route asset lost actor attribution: %#v", asset)
		}
	}
}

func TestAuthenticatedObjectAccessReportsOnlyRedactedSameRoleCandidate(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor := r.Header.Get("Authorization")
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+" "+actor)
		mu.Unlock()
		if r.Method != http.MethodGet {
			t.Errorf("request method = %q, want GET only", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/orders" && actor == "Bearer owner-fixture-token":
			_, _ = fmt.Fprint(w, `[{"id":"order-secret-id-7","owner":"user_a"}]`)
		case r.URL.Path == "/api/orders" && actor == "Bearer peer-fixture-token":
			_, _ = fmt.Fprint(w, `[]`)
		case r.URL.Path == "/api/orders/order-secret-id-7":
			_, _ = fmt.Fprint(w, `{"id":"order-secret-id-7","owner":"user_a","private_note":"fixture-private-body"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	profile, err := authprofile.Parse(strings.NewReader(fmt.Sprintf(`
version: 1
id: fixture-accounts
origin: %s
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
  - id: user_b
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_B_TOKEN
`, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	task := discoveryTask(t, server.URL)
	task.ID = "authenticated-object-access-fixture"
	task.ModuleID = "authenticated-object-access"
	task.ProfileID = "blackbox-full"
	task.AuthProfileID = profile.ID
	task.AuthActorID = "user_a"
	task.AuthActorRole = "user"
	task.AuthActorType = "bearer-env"
	task.Action = scope.ActionAuthenticated
	task.AuthorizedScope.Policy.AuthenticatedAudit = true
	task.AuthObjectProbes = []scanner.AuthObjectProbe{{
		ObjectSet: "orders", CollectionPath: "/api/orders", ObjectPathTemplate: "/api/orders/{order_id}", PathParameter: "order_id",
	}}
	gate := &countingGate{}
	ctx := requestgate.With(context.Background(), gate)
	adapter := Adapter{AuthProfile: &profile, CredentialLookup: func(name string) (string, bool) {
		switch name {
		case "PENTA_USER_A_TOKEN":
			return "owner-fixture-token", true
		case "PENTA_USER_B_TOKEN":
			return "peer-fixture-token", true
		default:
			return "", false
		}
	}}
	result := adapter.Run(ctx, task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 {
		t.Fatalf("Run status=%s reason=%q findings=%#v requests=%v; want one candidate", result.Status, result.Reason, result.Findings, requests)
	}
	finding := result.Findings[0]
	if finding.Classification != report.FindingPotentialIssue || finding.VerificationStatus != report.VerificationUnverified || finding.CWE != "CWE-639" || finding.Severity != "low" {
		t.Fatalf("finding classification = %#v; want low unverified CWE-639 candidate", finding)
	}
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	mu.Unlock()
	if len(gotRequests) != 4 || gate.calls != len(gotRequests) {
		t.Fatalf("requests=%v shared gate calls=%d; want four paced GETs", gotRequests, gate.calls)
	}
	encoded := fmt.Sprintf("%#v", result)
	for _, secret := range []string{"order-secret-id-7", "fixture-private-body", "owner-fixture-token", "peer-fixture-token"} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("result leaked raw object data or credentials %q: %s", secret, encoded)
		}
	}
	if !strings.Contains(encoded, "user_a") || !strings.Contains(encoded, "user_b") || !strings.Contains(encoded, "/api/orders/{order_id}") {
		t.Fatalf("finding lacks actor attribution or route template: %s", encoded)
	}
	if len(result.Evidence) == 0 {
		t.Fatal("result has no comparison evidence")
	}
	var first, second objectAccessOutcome
	if err := json.Unmarshal([]byte(result.Evidence[0].Content), &first); err != nil {
		t.Fatalf("decode first comparison evidence: %v", err)
	}
	secondResult := adapter.Run(ctx, task)
	if len(secondResult.Evidence) == 0 {
		t.Fatal("second run has no comparison evidence")
	}
	if err := json.Unmarshal([]byte(secondResult.Evidence[0].Content), &second); err != nil {
		t.Fatalf("decode second comparison evidence: %v", err)
	}
	if first.ObjectReference == "" || first.ObjectReference == second.ObjectReference {
		t.Fatalf("object references must be opaque and fresh per run: first=%q second=%q", first.ObjectReference, second.ObjectReference)
	}
}

func TestAuthenticatedObjectAccessSkipsObjectAlreadyListedForPeer(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/orders" {
			_, _ = fmt.Fprint(w, `[{"id":"order-1"}]`)
			return
		}
		_, _ = fmt.Fprint(w, `{"id":"order-1","status":"shared"}`)
	}))
	defer server.Close()
	profile := objectAccessFixtureProfile(t, server.URL)
	task := objectAccessFixtureTask(t, server.URL, profile)
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(string) (string, bool) { return "same-fixture-token", true }}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 {
		t.Fatalf("shared object result = status:%s findings:%#v; listed peer object must not be a BOLA candidate", result.Status, result.Findings)
	}
	if strings.Join(paths, ",") != "/api/orders,/api/orders/order-1,/api/orders" {
		t.Fatalf("GET routes = %v; peer detail must not be requested for an object already in its collection", paths)
	}
}

func TestAuthenticatedObjectAccessUsesConfiguredOwnerSeeds(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor := r.Header.Get("Authorization")
		mu.Lock()
		paths = append(paths, actor+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/orders" && actor == "Bearer owner-fixture-token":
			_, _ = fmt.Fprint(w, `[{"id":"order-a"},{"id":"order-b"},{"id":"order-c"},{"id":"order-seeded"}]`)
		case r.URL.Path == "/api/orders" && actor == "Bearer peer-fixture-token":
			_, _ = fmt.Fprint(w, `[]`)
		case strings.HasPrefix(r.URL.Path, "/api/orders/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/orders/")
			_, _ = fmt.Fprintf(w, `{"id":%q,"owner":"user_a"}`, id)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	profile := objectAccessFixtureProfile(t, server.URL)
	profile.OptionalSeeds = []authprofile.ObjectSeed{{ActorID: "user_a", ObjectSet: "orders", ObjectIDs: []string{"order-seeded"}}}
	task := objectAccessFixtureTask(t, server.URL, profile)
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(name string) (string, bool) {
		switch name {
		case "PENTA_USER_A_TOKEN":
			return "owner-fixture-token", true
		case "PENTA_USER_B_TOKEN":
			return "peer-fixture-token", true
		default:
			return "", false
		}
	}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 {
		t.Fatalf("seeded object result = status:%s findings:%#v checks:%#v; want one comparison for the selected seed", result.Status, result.Findings, result.Checks)
	}
	mu.Lock()
	gotPaths := strings.Join(paths, ",")
	mu.Unlock()
	if !strings.Contains(gotPaths, "/api/orders/order-seeded") || strings.Contains(gotPaths, "/api/orders/order-a") {
		t.Fatalf("requests did not honor the explicit owner seed: %s", gotPaths)
	}
	encoded := fmt.Sprintf("%#v", result)
	for _, rawID := range []string{"order-seeded", "order-a", "order-b", "order-c"} {
		if strings.Contains(encoded, rawID) {
			t.Fatalf("result leaked raw seeded or collection object ID %q: %s", rawID, encoded)
		}
	}
}

func TestAuthenticatedFunctionAccessCandidateRequiresMatchingRoleResponses(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor := r.Header.Get("Authorization")
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+" "+actor)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/admin/reports" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"reports":[{"id":"report-1","status":"ready"}]}`)
	}))
	defer server.Close()
	profile := objectAccessFixtureProfile(t, server.URL)
	profile.Actors[0].Role = "admin"
	profile.Actors[1].Role = "user"
	profile.FunctionAccess = []authprofile.FunctionAccessExpectation{{Path: "/api/admin/reports", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}}
	task := objectAccessFixtureTask(t, server.URL, profile)
	task.ModuleID = "authenticated-function-access"
	task.AuthActorRole = "admin"
	task.AuthFunctionProbes = []scanner.AuthFunctionProbe{{
		Path: "/api/admin/reports", RouteEvidenceSource: "safe-crawler", AllowedActorID: "user_a", DeniedActorID: "user_b", AllowedRole: "admin", DeniedRole: "user", AllowedObservedStatus: 200, DeniedObservedStatus: 200,
	}}
	gate := &countingGate{}
	ctx := requestgate.With(context.Background(), gate)
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(name string) (string, bool) {
		switch name {
		case "PENTA_USER_A_TOKEN":
			return "admin-fixture-token", true
		case "PENTA_USER_B_TOKEN":
			return "user-fixture-token", true
		default:
			return "", false
		}
	}}).Run(ctx, task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 || result.Findings[0].Classification != report.FindingPotentialIssue || result.Findings[0].VerificationStatus != report.VerificationUnverified {
		t.Fatalf("function-access result = status:%s reason:%q findings:%#v checks:%#v", result.Status, result.Reason, result.Findings, result.Checks)
	}
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	mu.Unlock()
	if len(gotRequests) != 2 || gate.calls != 2 || !strings.Contains(strings.Join(gotRequests, "\n"), "admin-fixture-token") || !strings.Contains(strings.Join(gotRequests, "\n"), "user-fixture-token") {
		t.Fatalf("function-access requests=%v shared gate calls=%d; want one paced GET per configured role actor", gotRequests, gate.calls)
	}
	encoded := fmt.Sprintf("%#v", result)
	for _, sensitive := range []string{"admin-fixture-token", "user-fixture-token", `"reports":[{"id":"report-1"`} {
		if strings.Contains(encoded, sensitive) {
			t.Fatalf("function-access result leaked credential or response body %q: %s", sensitive, encoded)
		}
	}
	if !strings.Contains(encoded, "/api/admin/reports") || !strings.Contains(encoded, "admin") || !strings.Contains(encoded, "user") {
		t.Fatalf("function-access evidence lacks route or explicit role mapping: %s", encoded)
	}
	if !strings.Contains(encoded, "route_evidence_source") || !strings.Contains(encoded, "safe-crawler") {
		t.Fatalf("function-access evidence lacks route inventory provenance: %s", encoded)
	}
}

func TestAuthenticatedFunctionAccessDoesNotTreatStatusOrDifferentJSONAsCandidate(t *testing.T) {
	for _, test := range []struct {
		name       string
		userStatus int
		userBody   string
	}{
		{name: "authorization denied", userStatus: http.StatusForbidden, userBody: `{"error":"forbidden"}`},
		{name: "different response", userStatus: http.StatusOK, userBody: `{"reports":[]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("Authorization") == "Bearer user-fixture-token" {
					w.WriteHeader(test.userStatus)
					_, _ = fmt.Fprint(w, test.userBody)
					return
				}
				_, _ = fmt.Fprint(w, `{"reports":[{"id":"report-1","status":"ready"}]}`)
			}))
			defer server.Close()
			profile := objectAccessFixtureProfile(t, server.URL)
			profile.Actors[0].Role = "admin"
			profile.Actors[1].Role = "user"
			profile.FunctionAccess = []authprofile.FunctionAccessExpectation{{Path: "/api/admin/reports", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}}
			task := objectAccessFixtureTask(t, server.URL, profile)
			task.ModuleID = "authenticated-function-access"
			task.AuthActorRole = "admin"
			deniedObservedStatus := 200
			if test.userStatus == http.StatusForbidden {
				deniedObservedStatus = http.StatusForbidden
			}
			task.AuthFunctionProbes = []scanner.AuthFunctionProbe{{
				Path: "/api/admin/reports", RouteEvidenceSource: "openapi", AllowedActorID: "user_a", DeniedActorID: "user_b", AllowedRole: "admin", DeniedRole: "user", AllowedObservedStatus: 200, DeniedObservedStatus: deniedObservedStatus,
			}}
			result := (Adapter{AuthProfile: &profile, CredentialLookup: func(name string) (string, bool) {
				if name == "PENTA_USER_A_TOKEN" {
					return "admin-fixture-token", true
				}
				return "user-fixture-token", true
			}}).Run(context.Background(), task)
			if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 {
				t.Fatalf("status-only/different response created a candidate: status=%s findings=%#v", result.Status, result.Findings)
			}
		})
	}
}

func TestAuthenticatedFunctionAccessRejectsUnsafePathBeforeNetwork(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()
	profile := objectAccessFixtureProfile(t, server.URL)
	profile.Actors[0].Role = "admin"
	profile.Actors[1].Role = "user"
	profile.FunctionAccess = []authprofile.FunctionAccessExpectation{{Path: "/api/admin/reports", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}}
	task := objectAccessFixtureTask(t, server.URL, profile)
	task.ModuleID = "authenticated-function-access"
	task.AuthActorRole = "admin"
	task.AuthFunctionProbes = []scanner.AuthFunctionProbe{{
		Path: "/api/admin/reports?user=1", RouteEvidenceSource: "openapi", AllowedActorID: "user_a", DeniedActorID: "user_b", AllowedRole: "admin", DeniedRole: "user", AllowedObservedStatus: 200, DeniedObservedStatus: 200,
	}}
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(string) (string, bool) { return "fixture-token", true }}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || requests != 0 {
		t.Fatalf("unsafe function-access probe = status:%s requests:%d; want denial before network", result.Status, requests)
	}
	task.AuthFunctionProbes[0].Path = "/api/admin/reports"
	task.AuthFunctionProbes[0].RouteEvidenceSource = "external-tool"
	result = (Adapter{AuthProfile: &profile, CredentialLookup: func(string) (string, bool) { return "fixture-token", true }}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || requests != 0 {
		t.Fatalf("unknown route provenance = status:%s requests:%d; want denial before network", result.Status, requests)
	}
}

func TestAuthenticatedFunctionAccessAllowsExplicitRootGETRoute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Errorf("root route request path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"service":"fixture"}`)
	}))
	defer server.Close()
	profile := objectAccessFixtureProfile(t, server.URL)
	profile.Actors[0].Role = "admin"
	profile.Actors[1].Role = "user"
	profile.FunctionAccess = []authprofile.FunctionAccessExpectation{{Path: "/", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}}
	task := objectAccessFixtureTask(t, server.URL, profile)
	task.ModuleID = "authenticated-function-access"
	task.AuthActorRole = "admin"
	task.AuthFunctionProbes = []scanner.AuthFunctionProbe{{Path: "/", RouteEvidenceSource: "openapi", AllowedActorID: "user_a", DeniedActorID: "user_b", AllowedRole: "admin", DeniedRole: "user", AllowedObservedStatus: 200, DeniedObservedStatus: 200}}
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(string) (string, bool) { return "fixture-token", true }}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 1 {
		t.Fatalf("root function-access result = status:%s findings:%#v reason:%q; want one unverified candidate", result.Status, result.Findings, result.Reason)
	}
}

func TestAuthenticatedObjectAccessRecordsPeerAuthorizationDenialWithoutCandidate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor := r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/orders" && actor == "Bearer owner-fixture-token":
			_, _ = fmt.Fprint(w, `[{"id":"order-1"}]`)
		case r.URL.Path == "/api/orders" && actor == "Bearer peer-fixture-token":
			_, _ = fmt.Fprint(w, `[]`)
		case r.URL.Path == "/api/orders/order-1" && actor == "Bearer owner-fixture-token":
			_, _ = fmt.Fprint(w, `{"id":"order-1","status":"private"}`)
		case r.URL.Path == "/api/orders/order-1" && actor == "Bearer peer-fixture-token":
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	profile := objectAccessFixtureProfile(t, server.URL)
	task := objectAccessFixtureTask(t, server.URL, profile)
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(name string) (string, bool) {
		if name == "PENTA_USER_A_TOKEN" {
			return "owner-fixture-token", true
		}
		if name == "PENTA_USER_B_TOKEN" {
			return "peer-fixture-token", true
		}
		return "", false
	}}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || len(result.Findings) != 0 {
		t.Fatalf("forbidden peer response = status:%s reason:%q findings:%#v; want completed comparison without candidate", result.Status, result.Reason, result.Findings)
	}
	if len(result.Checks) != 1 || result.Checks[0].Status != report.CheckCompleted || !strings.Contains(fmt.Sprintf("%#v", result.Evidence), "403") {
		t.Fatalf("authorization denial was not preserved as comparison evidence: checks=%#v evidence=%#v", result.Checks, result.Evidence)
	}
}

func TestAuthenticatedObjectAccessRejectsUnsafeProbeBeforeNetwork(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()
	profile := objectAccessFixtureProfile(t, server.URL)
	task := objectAccessFixtureTask(t, server.URL, profile)
	task.AuthObjectProbes[0].ObjectPathTemplate = "/api/orders/{order_id}/delete"
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(string) (string, bool) { return "fixture-token", true }}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || requests != 0 {
		t.Fatalf("unsafe object probe = status:%s requests:%d reason:%q; want denial before network", result.Status, requests, result.Reason)
	}
}

func objectAccessFixtureProfile(t *testing.T, origin string) authprofile.Profile {
	t.Helper()
	profile, err := authprofile.Parse(strings.NewReader(fmt.Sprintf(`
version: 1
id: fixture-accounts
origin: %s
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
  - id: user_b
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_B_TOKEN
`, origin)))
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func objectAccessFixtureTask(t *testing.T, origin string, profile authprofile.Profile) scanner.Task {
	t.Helper()
	task := discoveryTask(t, origin)
	task.ID = "authenticated-object-access-fixture"
	task.ModuleID = "authenticated-object-access"
	task.ProfileID = "blackbox-full"
	task.AuthProfileID = profile.ID
	task.AuthActorID = "user_a"
	task.AuthActorRole = "user"
	task.AuthActorType = "bearer-env"
	task.Action = scope.ActionAuthenticated
	task.AuthorizedScope.Policy.AuthenticatedAudit = true
	task.AuthObjectProbes = []scanner.AuthObjectProbe{{
		ObjectSet: "orders", CollectionPath: "/api/orders", ObjectPathTemplate: "/api/orders/{order_id}", PathParameter: "order_id",
	}}
	return task
}

func TestAuthenticatedObservationDoesNotFollowCrossOriginRedirect(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Authorization") != "Bearer fixture-user-a-token" {
			t.Errorf("Authorization = %q, want fixture bearer", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, "https://tenant.app.example.test/private", http.StatusFound)
	}))
	defer server.Close()
	profile, err := authprofile.Parse(strings.NewReader(fmt.Sprintf(`
version: 1
id: fixture-accounts
origin: %s
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
`, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	task := discoveryTask(t, server.URL)
	task.ModuleID = authenticatedObservationModuleID
	task.ProfileID = "blackbox-full"
	task.AuthProfileID = profile.ID
	task.AuthActorID = "user_a"
	task.AuthActorRole = "user"
	task.AuthActorType = "bearer-env"
	task.Action = scope.ActionAuthenticated
	task.AuthorizedScope.Policy.AuthenticatedAudit = true
	result := (Adapter{AuthProfile: &profile, CredentialLookup: func(string) (string, bool) { return "fixture-user-a-token", true }}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || requests != 1 {
		t.Fatalf("cross-origin redirect was followed or hidden: status=%s requests=%d reason=%q", result.Status, requests, result.Reason)
	}
	if strings.Contains(fmt.Sprintf("%#v", result), "fixture-user-a-token") {
		t.Fatalf("cross-origin redirect result exposed the credential: %#v", result)
	}
}

type countingGate struct{ calls int }

func (gate *countingGate) Wait(context.Context) error {
	gate.calls++
	return nil
}

func TestAdapterImportsOpenAPIOperationMetadataWithoutCallingOperations(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Method != http.MethodGet {
			t.Errorf("request method = %q, want GET only", r.Method)
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/" {
			_, _ = fmt.Fprint(w, `<a href="/openapi.json">API schema</a>`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"openapi":"3.0.3","info":{"title":"Synthetic API","version":"1"},"paths":{"/api/orders/{order_id}":{"get":{"parameters":[{"name":"order_id","in":"path"},{"name":"include","in":"query"}]},"post":{"requestBody":{"content":{"application/json":{"schema":{"type":"object"}}}}}},"/api/profile":{"get":{"parameters":[{"name":"private_access_token","in":"header"},{"name":"session_cookie","in":"cookie"}]}}}}`)
	}))
	defer server.Close()

	result := (Adapter{MaxPages: 10, MaxDepth: 2}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run status = %s, reason=%q", result.Status, result.Reason)
	}
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	mu.Unlock()
	if strings.Join(gotRequests, ",") != "GET /,GET /openapi.json" {
		t.Fatalf("requests = %v; OpenAPI operations must be inventoried, never invoked", gotRequests)
	}
	encoded := fmt.Sprintf("%#v", result.Assets) + fmt.Sprintf("%#v", result.Evidence)
	for _, want := range []string{"/api/orders/{order_id}", "path:order_id", "query:include", "GET", "POST", "openapi", "parameter_locations", "header", "cookie", "query", "path", "header:[sensitive-parameter]", "[REDACTED]"} {
		if !strings.Contains(encoded, want) {
			t.Errorf("OpenAPI inventory missing %q: %s", want, encoded)
		}
	}
	for _, secretLikeName := range []string{"private_access_token", "session_cookie"} {
		if strings.Contains(encoded, secretLikeName) {
			t.Errorf("sensitive OpenAPI parameter name %q was not sanitized: %s", secretLikeName, encoded)
		}
	}
}

func TestAdapterHonorsPageAndDepthBudgets(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/":
			_, _ = fmt.Fprint(w, `<a href="/one">one</a>`)
		case "/one":
			_, _ = fmt.Fprint(w, `<a href="/two">two</a>`)
		default:
			_, _ = fmt.Fprint(w, "ok")
		}
	}))
	defer server.Close()

	result := (Adapter{MaxPages: 2, MaxDepth: 1}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial {
		t.Fatalf("Run status = %s, want partial due to the depth/page bound; reason=%q", result.Status, result.Reason)
	}
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if strings.Join(gotPaths, ",") != "/,/one" {
		t.Fatalf("fetched paths = %v, want only root and depth-1 route", gotPaths)
	}
	if !strings.Contains(result.Reason, "budget") {
		t.Fatalf("partial result does not identify the budget: %q", result.Reason)
	}
}

func TestAdapterHonorsPageBudgetIndependentlyFromDepth(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<a href="/one">one</a>`)
	}))
	defer server.Close()
	result := (Adapter{MaxPages: 1, MaxDepth: 4}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "page budget") {
		t.Fatalf("Run status=%s reason=%q, want page-budget partial", result.Status, result.Reason)
	}
	if strings.Join(paths, ",") != "/" {
		t.Fatalf("fetched paths = %v, want only the first page", paths)
	}
}

func TestAdapterRejectsOutsideOriginRedirectBeforeRequest(t *testing.T) {
	var externalRequests int
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalRequests++
		w.WriteHeader(http.StatusOK)
	}))
	defer external.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, external.URL+"/escaped", http.StatusFound)
			return
		}
		t.Errorf("same-origin fixture received unexpected request %s", r.URL.Path)
	}))
	defer server.Close()

	result := (Adapter{}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "origin") {
		t.Fatalf("Run result = %#v, want a visible outside-origin partial", result)
	}
	if externalRequests != 0 {
		t.Fatalf("external origin received %d requests", externalRequests)
	}
}

func TestAdapterRequiresGETInCurrentScope(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()
	task := discoveryTask(t, server.URL)
	task.AuthorizedScope.Policy.AllowedMethods = []string{"HEAD"}

	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || requests != 0 {
		t.Fatalf("Run = %#v, requests=%d; GET must be authorized before any network activity", result, requests)
	}
}

func TestAdapterUsesStableEndpointIDsAcrossQueryValues(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<a href="/item?id=one">one</a><a href="/item?id=two">two</a>`)
	}))
	defer server.Close()
	result := (Adapter{MaxPages: 3, MaxDepth: 1}).Run(context.Background(), discoveryTask(t, server.URL))
	var ids []string
	for _, asset := range result.Assets {
		if asset.Type == "web_endpoint" && strings.Contains(asset.Address+fmt.Sprint(asset.Metadata), "/item") {
			ids = append(ids, asset.ID)
		}
	}
	if len(ids) != 1 {
		t.Fatalf("endpoint IDs = %v, want one deduplicated route independent of query values", ids)
	}
}

func TestAdapterFollowsOnlySameOriginRedirectAndDropsQueryValues(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", r.Method)
		}
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/landing?session=private-session-value", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	result := (Adapter{}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run status=%s reason=%q", result.Status, result.Reason)
	}
	if strings.Join(requests, ",") != "GET /,GET /landing" {
		t.Fatalf("requests = %v; redirect query values must not be sent", requests)
	}
	encoded := fmt.Sprintf("%#v%#v", result.Assets, result.Evidence)
	if strings.Contains(encoded, "private-session-value") {
		t.Fatal("redirect query value leaked into route metadata")
	}
}

func TestAdapterRejectsStateChangingSameOriginRedirectBeforeSecondRequest(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/logout", http.StatusFound)
			return
		}
		_, _ = fmt.Fprint(w, "logout action was reached")
	}))
	defer server.Close()

	result := (Adapter{}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial {
		t.Fatalf("Run status=%s reason=%q, want partial after unsafe redirect", result.Status, result.Reason)
	}
	if strings.Join(requests, ",") != "GET /" {
		t.Fatalf("requests = %v; unsafe same-origin redirect must not be followed", requests)
	}
}

func TestAdapterReportsFormFieldLimitAndContinuesDiscoveringLinks(t *testing.T) {
	var body strings.Builder
	body.WriteString(`<form action="/submit" method="post">`)
	for index := 0; index < 101; index++ {
		fmt.Fprintf(&body, `<input name="field_%03d">`, index)
	}
	body.WriteString(`</form><a href="/after-form">after</a>`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/" {
			_, _ = fmt.Fprint(w, body.String())
			return
		}
		_, _ = fmt.Fprint(w, "after")
	}))
	defer server.Close()

	result := (Adapter{MaxPages: 2, MaxDepth: 1}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial {
		t.Fatalf("Run status=%s reason=%q, want partial after the form field cap", result.Status, result.Reason)
	}
	var fieldCount, afterFormRoute int
	for _, asset := range result.Assets {
		if asset.Type == "web_form" {
			fields, _ := asset.Metadata["fields"].([]formField)
			fieldCount = len(fields)
		}
		if asset.Type == "web_endpoint" && strings.Contains(asset.Address, "/after-form") {
			afterFormRoute++
		}
	}
	if fieldCount != 100 {
		t.Fatalf("form field count = %d, want the bounded 100 fields", fieldCount)
	}
	if afterFormRoute != 1 {
		t.Fatalf("after-form route count = %d, want the parser to continue route discovery", afterFormRoute)
	}
}

func TestAdapterSanitizesCredentialLikeFormFieldNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<form action="/session" method="post"><input name="private_access_token"><input name="password"></form>`)
	}))
	defer server.Close()

	result := (Adapter{}).Run(context.Background(), discoveryTask(t, server.URL))
	encoded := fmt.Sprintf("%#v%#v", result.Assets, result.Evidence)
	for _, sensitiveName := range []string{"private_access_token", "password"} {
		if strings.Contains(encoded, sensitiveName) {
			t.Errorf("credential-like form field name %q was not sanitized: %s", sensitiveName, encoded)
		}
	}
	if !strings.Contains(encoded, "[sensitive-parameter]") {
		t.Fatalf("sanitized form field marker missing from result: %s", encoded)
	}
}

func TestAdapterReportsOpenAPIOperationLimitAsPartial(t *testing.T) {
	var spec strings.Builder
	spec.WriteString(`{"openapi":"3.0.3","paths":{`)
	for index := 0; index < maxOpenAPIOperations+1; index++ {
		if index > 0 {
			spec.WriteByte(',')
		}
		fmt.Fprintf(&spec, `"/route-%04d":{"get":{}}`, index)
	}
	spec.WriteString(`}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<a href="/openapi.json">schema</a>`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, spec.String())
	}))
	defer server.Close()

	result := (Adapter{MaxPages: 2, MaxDepth: 1}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial {
		t.Fatalf("Run status=%s reason=%q, want partial at the OpenAPI operation limit", result.Status, result.Reason)
	}
	operationCount := 0
	for _, asset := range result.Assets {
		if asset.Type == "api_operation" {
			operationCount++
		}
	}
	if operationCount != maxOpenAPIOperations {
		t.Fatalf("OpenAPI operation count=%d, want the explicit %d-operation bound", operationCount, maxOpenAPIOperations)
	}
}

func TestAdapterKeepsDifferentFormsWithSameActionSeparate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/" {
			_, _ = fmt.Fprint(w, `<form action="/submit" method="post"><input name="email" type="email"></form><form action="/submit" method="post"><textarea name="comment"></textarea></form>`)
			return
		}
		_, _ = fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	result := (Adapter{}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run status=%s reason=%q, want completed", result.Status, result.Reason)
	}
	var names [][]string
	for _, asset := range result.Assets {
		if asset.Type != "web_form" {
			continue
		}
		fields, _ := asset.Metadata["fields"].([]formField)
		fieldNames := make([]string, 0, len(fields))
		for _, field := range fields {
			fieldNames = append(fieldNames, field.Name)
		}
		names = append(names, fieldNames)
	}
	if len(names) != 2 {
		t.Fatalf("form count=%d, want two forms with different field schemas: %#v", len(names), names)
	}
	seen := map[string]bool{}
	for _, fields := range names {
		if len(fields) == 1 {
			seen[fields[0]] = true
		}
	}
	if !seen["email"] || !seen["comment"] {
		t.Fatalf("form field schemas = %#v, want email and comment preserved separately", names)
	}
}

func TestAdapterLinksSanitizedEvidenceToSkippedRoutes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<a href="/logout?token=private-token-value">logout</a><a href="https://outside.invalid/admin?session=private-session-value">external</a>`)
	}))
	defer server.Close()

	result := (Adapter{}).Run(context.Background(), discoveryTask(t, server.URL))
	skippedCount := 0
	evidenceByID := make(map[string]report.Evidence, len(result.Evidence))
	for _, evidence := range result.Evidence {
		evidenceByID[evidence.ID] = evidence
	}
	for _, check := range result.Checks {
		if check.Status != report.CheckSkipped {
			continue
		}
		skippedCount++
		if len(check.EvidenceIDs) == 0 {
			t.Errorf("skipped route check %q has no evidence link", check.ID)
			continue
		}
		for _, evidenceID := range check.EvidenceIDs {
			if _, exists := evidenceByID[evidenceID]; !exists {
				t.Errorf("skipped route check %q references missing evidence %q", check.ID, evidenceID)
			}
		}
	}
	if skippedCount != 2 {
		t.Fatalf("skipped check count=%d, want same-origin stateful and external routes", skippedCount)
	}
	encoded := fmt.Sprintf("%#v%#v", result.Assets, result.Evidence)
	for _, secret := range []string{"private-token-value", "private-session-value"} {
		if strings.Contains(encoded, secret) {
			t.Errorf("skipped route evidence leaked query value %q", secret)
		}
	}
}

func TestAdapterRejectsAnyUnapprovedResolvedAddressBeforeDial(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	task := discoveryTask(t, "http://app.example.test:"+strconv.Itoa(port))
	parsedTarget, err := target.Parse("http://app.example.test:" + strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	task.Target = parsedTarget[0]
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"app.example.test"}}
	result := (Adapter{Resolver: fixedResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || requests != 0 {
		t.Fatalf("Run status=%s requests=%d reason=%q; unapproved resolved IP must be blocked before dial", result.Status, requests, result.Reason)
	}
}

func TestAdapterRejectsResolvedAddressSetAboveHostBudgetBeforeDial(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	task := discoveryTask(t, "http://app.example.test:"+strconv.Itoa(port))
	task.AuthorizedScope.Targets = scope.Targets{
		Domains: []string{"app.example.test"},
		IPs:     []string{"127.0.0.1", "127.0.0.2"},
	}
	task.MaxResolvedAddresses = 1
	resolver := fixedResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}}

	result := (Adapter{Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || requests != 0 || !strings.Contains(result.Reason, "host budget") {
		t.Fatalf("Run status=%s requests=%d reason=%q; address set over the host budget must be rejected before dial", result.Status, requests, result.Reason)
	}
}

func TestAdapterStopsAtResponseByteBudgetWithoutStoringBody(t *testing.T) {
	secret := strings.Repeat("private-response-body", 50)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, secret)
	}))
	defer server.Close()
	result := (Adapter{MaxResponseBytes: 64}).Run(context.Background(), discoveryTask(t, server.URL))
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "body limit") {
		t.Fatalf("Run status=%s reason=%q, want partial body limit", result.Status, result.Reason)
	}
	if strings.Contains(fmt.Sprintf("%#v%#v", result.Assets, result.Evidence), secret) {
		t.Fatal("over-limit response body leaked into result")
	}
}

func TestAdapterRejectsResponseHeadersAboveBound(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("X-Bulk", strings.Repeat("x", maxResponseHeader))
		_, _ = fmt.Fprint(w, "synthetic body")
	}))
	defer server.Close()

	result := (Adapter{}).Run(context.Background(), discoveryTask(t, server.URL))
	if requests != 1 {
		t.Fatalf("fixture requests = %d, want exactly one bounded local GET", requests)
	}
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "request failed") {
		t.Fatalf("Run status=%s reason=%q, want a visible partial result after oversized response headers", result.Status, result.Reason)
	}
	if len(result.Assets) != 0 || len(result.Evidence) != 0 {
		t.Fatalf("oversized response metadata was retained: assets=%#v evidence=%#v", result.Assets, result.Evidence)
	}
}

func TestAdapterHonorsTaskDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		_, _ = fmt.Fprint(w, "<html>late</html>")
	}))
	defer server.Close()
	task := discoveryTask(t, server.URL)
	task.Timeout = 40 * time.Millisecond
	started := time.Now()
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionFailedTimeout {
		t.Fatalf("Run status=%s reason=%q, want timeout", result.Status, result.Reason)
	}
	if elapsed := time.Since(started); elapsed > 150*time.Millisecond {
		t.Fatalf("adapter exceeded task deadline by too long: %s", elapsed)
	}
}

func TestAdapterAppliesRateToEveryGETRequest(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/" {
			_, _ = fmt.Fprint(w, `<a href="/a">a</a><a href="/b">b</a>`)
			return
		}
		_, _ = fmt.Fprint(w, "ok")
	}))
	defer server.Close()
	task := discoveryTask(t, server.URL)
	task.Rate = 2
	started := time.Now()
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || requests != 3 {
		t.Fatalf("Run status=%s requests=%d reason=%q", result.Status, requests, result.Reason)
	}
	if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
		t.Fatalf("three GET requests completed in %s, expected pacing at 2 requests/second", elapsed)
	}
}

func TestParseOpenAPIRejectsYAMLAliasAndMultipleDocuments(t *testing.T) {
	for name, fixture := range map[string][]byte{
		"alias":    []byte("openapi: 3.0.0\npaths: &paths\n  /a:\n    get: {}\nother: *paths\n"),
		"multiple": []byte("openapi: 3.0.0\npaths: {}\n---\nopenapi: 3.0.0\npaths: {}\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseOpenAPI(fixture); err == nil {
				t.Fatal("parseOpenAPI accepted an alias or multiple-document YAML input")
			}
		})
	}
}

type fixedResolver struct {
	addresses []netip.Addr
	err       error
}

func (resolver fixedResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return append([]netip.Addr(nil), resolver.addresses...), resolver.err
}

func discoveryTask(t *testing.T, rawURL string) scanner.Task {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	parsedTarget, err := target.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return scanner.Task{
		ID: "web-route-discovery-fixture", ModuleID: "web-route-discovery", ProfileID: "web-application",
		Target: parsedTarget[0], Port: port, Action: scope.ActionActive, Category: "http", Method: http.MethodGet,
		Rate: 1000, Concurrency: 1, HostsRequested: 1, Timeout: 5 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "local fixture", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1", "::1"}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 1000, MaxConcurrency: 1, MaxHosts: 8,
				AllowedPorts: []int{port}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"},
			},
		},
	}
}
