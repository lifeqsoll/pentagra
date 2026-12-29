package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode"
)

func TestMarkdownIncludesRequiredSections(t *testing.T) {
	var output bytes.Buffer
	if err := WriteMarkdown(&output, sampleReport()); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	if !strings.Contains(output.String(), "Report schema: "+ReportSchemaVersion) {
		t.Fatalf("Markdown report omitted its schema version: %s", output.String())
	}
	expected := []string{
		"Executive Summary", "Engagement Information", "Scope and Restrictions", "Methodology",
		"Execution Overview", "Coverage and Limitations", "Asset Inventory", "Findings Summary",
		"Detailed Findings", "Evidence References", "Remediation Recommendations", "Tool Versions",
		"Execution Errors", "Conclusion",
	}
	var got []string
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.HasPrefix(line, "## ") {
			got = append(got, strings.TrimPrefix(line, "## "))
		}
	}
	if strings.Join(got, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("Markdown sections = %q; want ordered sections %q", got, expected)
	}
}

func TestMarkdownReportVariantsAndLanguages(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-http", ModuleID: "http-analysis", ModuleVersion: "2.1.0", ToolID: "fixture-http",
		Status: ExecutionPartial, Reason: "one route was not tested", StartedAt: testTime(), CompletedAt: testTime().Add(time.Second),
		Checks: []CheckResult{
			{ID: "http-root", Name: "GET /", ModuleID: "http-analysis", Required: true, Status: CheckCompleted, EvidenceIDs: []string{"evidence-1"}},
			{ID: "http-private", Name: "GET /private", ModuleID: "http-analysis", Required: true, Status: CheckNotSupported, SkipReason: "authentication fixture unavailable"},
		},
	}}
	input.Tools = []ToolSnapshot{{ToolID: "fixture-http", DisplayName: "Fixture HTTP", DetectedVersion: "2.1.0", VersionDetectionStatus: VersionDetectionDetected, Availability: ToolAvailabilityAvailable, UsageStatus: ToolUsageUsed}}

	tests := []struct {
		name     string
		options  MarkdownOptions
		contains []string
		omits    []string
	}{
		{
			name:     "client english",
			options:  MarkdownOptions{Variant: ReportVariantClient, Language: ReportLanguageEnglish},
			contains: []string{"# Client Report", "## Executive Summary", "## Scope and Authorization", "## Coverage", "finding-1", "partial"},
			omits:    []string{"Technical Evidence", "http-private", "fixture-http"},
		},
		{
			name:     "technical russian",
			options:  MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageRussian},
			contains: []string{"# Технический отчёт", "## Выполнение проверок", "http-analysis", "http-private", "evidence-1", "fixture-http", "2.1.0"},
			omits:    []string{"# Client Report"},
		},
		{
			name:     "both english",
			options:  MarkdownOptions{Variant: ReportVariantBoth, Language: ReportLanguageEnglish},
			contains: []string{"# Client and Technical Report", "## Executive Summary", "## Technical Evidence", "finding-1", "http-private"},
		},
		{
			name:     "both languages",
			options:  MarkdownOptions{Variant: ReportVariantBoth, Language: ReportLanguageAll},
			contains: []string{"# Client and Technical Report", "# Клиентский и технический отчёт", "## Executive Summary", "## Резюме", "finding-1", "http-private"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			if err := WriteMarkdownWithOptions(&output, input, test.options); err != nil {
				t.Fatalf("WriteMarkdownWithOptions(): %v", err)
			}
			got := output.String()
			for _, value := range test.contains {
				if !markdownReportContains(got, value) {
					t.Errorf("report omitted %q: %s", value, got)
				}
			}
			for _, value := range test.omits {
				if markdownReportContains(got, value) {
					t.Errorf("report unexpectedly contains %q: %s", value, got)
				}
			}
			if test.name == "both languages" && strings.Count(got, "### "+escapeMarkdown("finding-1")) != 4 {
				t.Errorf("bilingual report did not preserve one stable finding ID in both variants and languages: %s", got)
			}
		})
	}
}

func TestMarkdownReportVariantsPreserveOlderSchemaInput(t *testing.T) {
	var legacy Report
	legacyJSON := []byte(`{"schema_version":"2","id":"legacy-report","generated_at":"2026-12-01T00:00:00Z","summary":"Legacy report summary","tool_versions":{"penta":"1.0.0"}}`)
	if err := json.Unmarshal(legacyJSON, &legacy); err != nil {
		t.Fatalf("decode legacy report: %v", err)
	}
	canonical := CanonicalizeReport(legacy)
	if canonical.SchemaVersion != ReportSchemaVersion || canonical.ID != "legacy-report" || canonical.Summary != "Legacy report summary" || canonical.Coverage == nil || canonical.Coverage.State != CoverageUnknown {
		t.Fatalf("legacy report canonicalization changed existing fields or lost unknown coverage: %#v", canonical)
	}
	var output bytes.Buffer
	if err := WriteMarkdownWithOptions(&output, legacy, MarkdownOptions{Variant: ReportVariantBoth, Language: ReportLanguageAll}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(legacy): %v", err)
	}
	for _, expected := range []string{"# Client and Technical Report", "# Клиентский и технический отчёт", "Legacy report summary", "Per-check coverage is unknown", "Покрытие проверок неизвестно", "legacy-report"} {
		if !markdownReportContains(output.String(), expected) {
			t.Errorf("legacy schema report omitted %q: %s", expected, output.String())
		}
	}
}

func TestMarkdownReportsRenderSavedContinuation(t *testing.T) {
	input := Report{
		GeneratedAt: testTime(), ExecutionStatus: ExecutionPartial,
		Continuation: &AuditContinuation{
			Reason: ContinuationParentDeadline, RemainingTasks: 3, TaskTimeoutSum: 2 * time.Minute,
			TasksWithoutTimeout: 1, AdapterRequestVolumeUnknown: true, AdditionalWorkUnknown: true,
		},
	}
	var legacy bytes.Buffer
	if err := WriteMarkdown(&legacy, input); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legacy.String(), "| Tasks remaining | 3 |") {
		t.Fatal("default Markdown omitted the saved continuation")
	}
	for _, variant := range []ReportVariant{ReportVariantClient, ReportVariantTechnical, ReportVariantBoth} {
		var output bytes.Buffer
		if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: variant, Language: ReportLanguageAll}); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"| Tasks remaining | 3 |", "| Задач к продолжению | 3 |",
			"| Tasks without a timeout | 1 |", "| Задач без тайм-аута | 1 |",
			"Число запросов внутри адаптеров неизвестно", "Additional tasks that may be added during continuation are unknown",
		} {
			if !markdownReportContains(output.String(), want) {
				t.Errorf("%s report omitted %q", variant, want)
			}
		}
	}
	input.ExecutionStatus = ExecutionCompleted
	if err := input.Validate(); err == nil {
		t.Fatal("completed report accepted a stale continuation")
	}
}

func TestMarkdownReportsDistinguishOriginalAndResumeScope(t *testing.T) {
	input := Report{GeneratedAt: testTime(), Scope: AuditScope{
		Targets: []string{"app.example.test"},
		Grants:  &ScopeGrants{DeclaredAuthorized: true, ExactDomains: []string{"app.example.test"}, WildcardDomains: []string{"*.example.test"}},
		ResumeScope: &ScopeAuthorization{
			Grants:       &ScopeGrants{DeclaredAuthorized: true, ExactDomains: []string{"other.example.test"}, ExpiresAt: "2099-01-02T03:00:00Z"},
			Exclusions:   []string{"domain:private.example.test"},
			Restrictions: &ScopeRestrictions{AllowedPorts: []int{8443}, AllowedMethods: []string{"HEAD"}},
		},
	}}
	var output bytes.Buffer
	for _, render := range []func() error{
		func() error { return WriteMarkdown(&output, input) },
		func() error {
			return WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantBoth, Language: ReportLanguageAll})
		},
	} {
		output.Reset()
		if err := render(); err != nil {
			t.Fatal(err)
		}
		original, current, found := strings.Cut(output.String(), "### Scope supplied on resume\n")
		if !found || !strings.Contains(original, "### Original scope\n") || !markdownReportContains(original, "*.example.test") {
			t.Error("original scope or wildcard grant missing")
		}
		for _, expected := range []string{"other.example.test", "2099-01-02T03:00:00Z", "private.example.test", "| allowed ports | 8443 |", "| allowed methods | HEAD |"} {
			if !markdownReportContains(current, expected) {
				t.Errorf("resume scope omitted %q", expected)
			}
		}
	}
	if !strings.Contains(output.String(), "### Исходная область разрешения\n") || !strings.Contains(output.String(), "### Область разрешения при возобновлении\n") {
		t.Error("Russian report did not label the scope snapshots")
	}
}

func TestAuthenticatedObjectAccessCandidateUsesSelectedMarkdownLanguage(t *testing.T) {
	input := sampleReport()
	input.Findings = []Finding{{
		ID: "object-candidate", Title: "Cross-account object access needs manual review",
		Description: "A same-role peer actor fetched an object absent from its own collection, and the bounded detail response matched the owner's response. This is a candidate only: the application may intentionally expose shared objects, and PENTAGRA cannot infer ownership policy from these responses.",
		Rationale:   "peer detail returned the same object identifier and canonical response; ownership policy needs manual confirmation",
		Category:    "access-control", Severity: "low", CWE: "CWE-639", Asset: "https://app.example.test/api/orders/{order_id}",
		EvidenceID: "object-evidence", EvidenceIDs: []string{"object-evidence"},
		VerificationStatus: VerificationUnverified, Classification: FindingPotentialIssue,
		Impact:      "If the resource is intended to be private to its owner, another authenticated account may be able to read it by object identifier.",
		Remediation: "Confirm the intended sharing policy and enforce object ownership or explicit authorization on every object-level read.",
	}}
	input.Evidence = append(input.Evidence, Evidence{ID: "object-evidence", Kind: "authenticated_object_access_comparison", Summary: "Bounded same-role authenticated GET comparison; response bodies and raw object identifiers were not retained"})
	var russian bytes.Buffer
	if err := WriteMarkdownWithOptions(&russian, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageRussian}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(ru): %v", err)
	}
	for _, expected := range []string{
		"Проверка межаккаунтного доступа к объекту требует ручного анализа",
		"Это только кандидат: приложение может намеренно открывать общие объекты",
		"Проверьте ожидаемую политику общего доступа и контролируйте владение объектом",
	} {
		if !strings.Contains(russian.String(), escapeMarkdown(expected)) {
			t.Errorf("Russian technical report omitted localized object-access text %q: %s", expected, russian.String())
		}
	}
	if strings.Contains(russian.String(), "Cross-account object access needs manual review") {
		t.Fatalf("Russian report retained the generated English object-access title: %s", russian.String())
	}
	var bilingual bytes.Buffer
	if err := WriteMarkdownWithOptions(&bilingual, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageAll}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(all): %v", err)
	}
	if !strings.Contains(bilingual.String(), "Cross\\-account object access needs manual review") || !strings.Contains(bilingual.String(), "Проверка межаккаунтного доступа к объекту требует ручного анализа") {
		t.Fatalf("bilingual report omitted one generated object-access language: %s", bilingual.String())
	}
}

func TestAuthenticatedFunctionAccessCandidateUsesSelectedMarkdownLanguage(t *testing.T) {
	input := sampleReport()
	input.Findings = []Finding{{
		ID: "function-candidate", Title: "Function access needs manual review",
		Description: "An actor in a role explicitly listed as denied received the same bounded JSON response as an allowed-role actor for this GET route. This is an unverified candidate: the configured role expectation may not reflect the application's intended policy.",
		Rationale:   "the explicitly denied role received a bounded JSON response matching the allowed-role baseline",
		Category:    "access-control", Severity: "low", Asset: "https://app.example.test/api/admin/reports",
		EvidenceID: "function-evidence", EvidenceIDs: []string{"function-evidence"}, VerificationStatus: VerificationUnverified,
		Classification: FindingPotentialIssue,
		Impact:         "If the configured role expectation is correct, a lower-privileged actor may be able to read a function response reserved for another role.",
		Remediation:    "Confirm the intended role policy and enforce authorization for this function on every request.",
	}}
	input.Evidence = append(input.Evidence, Evidence{ID: "function-evidence", Kind: "authenticated_function_access_comparison", Summary: "Explicit role expectation compared two bounded same-origin GET responses; response bodies and credentials were not retained"})
	input.ModuleExecutions = append(input.ModuleExecutions, ModuleExecution{ID: "function-execution", ModuleID: "authenticated-function-access", Status: ExecutionCompleted, Checks: []CheckResult{{
		ID: "function-check", Name: "Authenticated function access comparison", ModuleID: "authenticated-function-access", Required: true, Status: CheckCompleted, EvidenceIDs: []string{"function-evidence"},
	}}})
	var russian bytes.Buffer
	if err := WriteMarkdownWithOptions(&russian, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageRussian}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(ru): %v", err)
	}
	for _, expected := range []string{
		"Проверка функционального доступа требует ручного анализа",
		"Актёр с ролью, явно указанной как запрещённая",
		"Сравнение функционального доступа по ролям",
		"Явное ожидание ролей проверено сравнением двух ограниченных GET-ответов",
	} {
		if !strings.Contains(russian.String(), escapeMarkdown(expected)) {
			t.Errorf("Russian technical report omitted localized function-access text %q: %s", expected, russian.String())
		}
	}
	if strings.Contains(russian.String(), "Function access needs manual review") {
		t.Fatalf("Russian report retained the generated English function-access title: %s", russian.String())
	}
	var bilingual bytes.Buffer
	if err := WriteMarkdownWithOptions(&bilingual, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageAll}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(all): %v", err)
	}
	if !strings.Contains(bilingual.String(), "Function access needs manual review") || !strings.Contains(bilingual.String(), "Проверка функционального доступа требует ручного анализа") {
		t.Fatalf("bilingual report omitted one generated function-access language: %s", bilingual.String())
	}
}

func TestLocalizedMarkdownTranslatesKnownGeneratedTextAndPreservesUnknownText(t *testing.T) {
	input := sampleReport()
	input.Coverage = &CoverageSummary{
		State: CoveragePartial, TotalChecks: 2, RequiredChecks: 2, CompletedChecks: 1,
		CompletedRequiredChecks: 1, SkippedChecks: 1,
	}
	input.Limitations = []string{
		CoverageLimitation(CoveragePartial),
		"Target-provided note: module was explicitly excluded for https://target.example/path?mode=raw",
	}
	input.Warnings = []string{
		"This profile runs scoped DNS/TLS/HTTP checks, adaptive GET route discovery, and read-only SQLi/XSS checks; approved POST markers require separate scope and resume consent. When --auth-profile provides at least two supported same-role actors and discovery finds a supported OpenAPI GET collection/detail pair, PENTAGRA performs bounded cross-actor comparisons and reports only unverified BOLA candidates when an object absent from a peer collection returns the same identifier and canonical response. Ownership policy cannot be inferred. BFLA comparisons require explicit function_access rules and exact GET routes backed by scoped OpenAPI or safe same-origin crawler evidence; allowed-role success and denied-role success or explicit denial are rechecked; other functions remain not tested. Active ZAP rules and non-web protocol-specific audits remain not tested.",
		"Expected function-access mapping for GET /api/admin/reports was not tested because discovery did not find that exact OpenAPI operation or safe crawler route.",
		"No scoped HTTP service evidence was available; route discovery and parameter validation were not scheduled.",
		"web parameter validation skipped 3 discovered candidate(s) by the GET-only, path-safety, scope, and candidate-limit policies.",
		"Web parameter validation was not scheduled because no eligible safe GET parameters were found.",
		"Web parameter validation is partial because the candidate limit was reached.",
		"Web parameter validation was denied by the authorized scope.",
		"web POST marker validation skipped 2 discovered form candidate(s) by field-safety, path-safety, exact-route approval, scope, or candidate-limit policies.",
		"Discovered POST forms were not tested. Review the saved route inventory, then resume with --allow-post and an exact --allow-post-route.",
		"A plain POST marker may remain as a test record; its marker ID and outcome are recorded in evidence.",
		"Discovered POST forms were not tested because no exact --allow-post-route path was selected.",
		"No approved POST route matched an eligible discovered form; no POST request was sent.",
	}
	input.Evidence[0].SourceType = EvidenceSourceSelfReported
	input.Evidence[0].Interpretation = "service claims missing header"
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-fixture", ModuleID: "fixture-module", ToolID: "fixture-tool", Status: ExecutionSkippedConfiguration,
		Reason: "module was explicitly excluded",
		Checks: []CheckResult{{
			ID: "check-prereq", Name: "fixture prerequisite", ModuleID: "fixture-module", Required: true,
			Status: CheckSkipped, SkipReason: "execution prerequisite was unavailable",
		}, {
			ID: "check-complete", Name: "fixture completed check", ModuleID: "fixture-module", Required: true, Status: CheckCompleted,
		}},
	}}

	const (
		englishCoverage       = "Coverage is partial; absence of findings does not establish that no issues exist."
		russianCoverage       = "Покрытие неполное; отсутствие находок не доказывает отсутствие проблем."
		englishConfidence     = "The claim is based on a statement made by the observed service and may be spoofed."
		russianConfidence     = "Утверждение основано на заявлении наблюдаемого сервиса, которое может быть подделано."
		englishModuleReason   = "module was explicitly excluded"
		russianModuleReason   = "Модуль явно исключён."
		englishCheckReason    = "execution prerequisite was unavailable"
		russianCheckReason    = "Предварительное условие выполнения недоступно."
		unknownTargetText     = "Target-provided note: module was explicitly excluded for https://target.example/path?mode=raw"
		englishRouteEvidence  = "Expected function-access mapping for GET /api/admin/reports was not tested because discovery did not find that exact OpenAPI operation or safe crawler route."
		russianRouteEvidence  = "Ожидаемое правило function_access для GET /api/admin/reports не проверялось: точный маршрут не найден в OpenAPI или безопасном crawler inventory."
		englishAdaptiveGap    = "This profile runs scoped DNS/TLS/HTTP checks, adaptive GET route discovery, and read-only SQLi/XSS checks; approved POST markers require separate scope and resume consent. When --auth-profile provides at least two supported same-role actors and discovery finds a supported OpenAPI GET collection/detail pair, PENTAGRA performs bounded cross-actor comparisons and reports only unverified BOLA candidates when an object absent from a peer collection returns the same identifier and canonical response. Ownership policy cannot be inferred. BFLA comparisons require explicit function_access rules and exact GET routes backed by scoped OpenAPI or safe same-origin crawler evidence; allowed-role success and denied-role success or explicit denial are rechecked; other functions remain not tested. Active ZAP rules and non-web protocol-specific audits remain not tested."
		russianAdaptiveGap    = "Профиль выполняет проверки DNS/TLS/HTTP, адаптивное обнаружение маршрутов через GET и read-only SQLi/XSS. Одобренные POST-маркеры требуют отдельного разрешения scope и повторного согласия при возобновлении. Если --auth-profile содержит как минимум двух поддерживаемых учётных записей одной роли и обнаружена поддерживаемая OpenAPI GET-пара коллекции и объекта, PENTAGRA выполняет ограниченные сравнения между учётными записями и сообщает только неподтверждённые кандидаты BOLA, когда объект отсутствует в коллекции соседней учётной записи, но возвращается с тем же идентификатором и каноническим ответом. Политику владения нельзя вывести из ответов. Сравнения BFLA требуют явных правил function_access и точных GET-маршрутов из OpenAPI или безопасного same-origin crawler. Успешный ответ разрешённой роли и успешный ответ либо отказ 401/403/404 запрещённой роли перепроверяются; остальные функции не проверяются. Активные правила ZAP и профильные проверки не-веб протоколов пока не тестировались."
		englishNoHTTP         = "No scoped HTTP service evidence was available; route discovery and parameter validation were not scheduled."
		russianNoHTTP         = "Нет свидетельств доступного HTTP-сервиса в scope; обнаружение маршрутов и проверка параметров не запускались."
		englishSkipped        = "web parameter validation skipped 3 discovered candidate(s) by the GET-only, path-safety, scope, and candidate-limit policies."
		russianSkipped        = "Веб-проверка параметров пропустила кандидатов: 3. Применены ограничения GET, безопасности путей, scope и лимита кандидатов."
		englishNotScheduled   = "Web parameter validation was not scheduled because no eligible safe GET parameters were found."
		russianNotScheduled   = "Проверка параметров не запускалась: безопасные параметры GET не обнаружены."
		englishPartial        = "Web parameter validation is partial because the candidate limit was reached."
		russianPartial        = "Проверка параметров выполнена частично: достигнут лимит кандидатов."
		englishDenied         = "Web parameter validation was denied by the authorized scope."
		russianDenied         = "Проверка параметров запрещена текущей областью разрешения."
		englishPostSkipped    = "web POST marker validation skipped 2 discovered form candidate(s) by field-safety, path-safety, exact-route approval, scope, or candidate-limit policies."
		russianPostSkipped    = "Веб-проверка POST-маркеров пропустила кандидатов: 2. Применены ограничения полей, безопасности путей, точного подтверждения маршрута, scope и лимита кандидатов."
		englishPostConsent    = "Discovered POST forms were not tested. Review the saved route inventory, then resume with --allow-post and an exact --allow-post-route."
		russianPostConsent    = "POST-формы не проверялись. Просмотрите сохранённый список маршрутов и возобновите аудит с --allow-post и точным путём через --allow-post-route."
		englishPostMayRemain  = "A plain POST marker may remain as a test record; its marker ID and outcome are recorded in evidence."
		russianPostMayRemain  = "Обычный POST-маркер может остаться тестовой записью; его ID и результат сохранены в свидетельствах."
		englishRouteSelection = "Discovered POST forms were not tested because no exact --allow-post-route path was selected."
		russianRouteSelection = "Обнаруженные POST-формы не проверялись: точный путь не был подтверждён через --allow-post-route."
		englishRouteMiss      = "No approved POST route matched an eligible discovered form; no POST request was sent."
		russianRouteMiss      = "Подтверждённый POST-маршрут не совпал с подходящей обнаруженной формой; POST-запрос не отправлялся."
	)

	for _, test := range []struct {
		language ReportLanguage
		want     []string
	}{
		{language: ReportLanguageEnglish, want: []string{englishCoverage, englishConfidence, englishModuleReason, englishCheckReason, englishAdaptiveGap, englishRouteEvidence, englishNoHTTP, englishSkipped, englishNotScheduled, englishPartial, englishDenied, englishPostSkipped, englishPostConsent, englishPostMayRemain, englishRouteSelection, englishRouteMiss, unknownTargetText}},
		{language: ReportLanguageRussian, want: []string{russianCoverage, russianConfidence, russianModuleReason, russianCheckReason, russianAdaptiveGap, russianRouteEvidence, russianNoHTTP, russianSkipped, russianNotScheduled, russianPartial, russianDenied, russianPostSkipped, russianPostConsent, russianPostMayRemain, russianRouteSelection, russianRouteMiss, unknownTargetText}},
		{language: ReportLanguageAll, want: []string{englishCoverage, russianCoverage, englishConfidence, russianConfidence, englishModuleReason, russianModuleReason, englishCheckReason, russianCheckReason, englishAdaptiveGap, russianAdaptiveGap, englishRouteEvidence, russianRouteEvidence, englishNoHTTP, russianNoHTTP, englishSkipped, russianSkipped, englishNotScheduled, russianNotScheduled, englishPartial, russianPartial, englishDenied, russianDenied, englishPostSkipped, russianPostSkipped, englishPostConsent, russianPostConsent, englishPostMayRemain, russianPostMayRemain, englishRouteSelection, russianRouteSelection, englishRouteMiss, russianRouteMiss, unknownTargetText}},
	} {
		var output bytes.Buffer
		if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: test.language}); err != nil {
			t.Fatalf("WriteMarkdownWithOptions(language=%s): %v", test.language, err)
		}
		for _, expected := range test.want {
			if !markdownReportContains(output.String(), expected) {
				t.Errorf("language %s omitted %q: %s", test.language, expected, output.String())
			}
		}
	}
}

func markdownReportContains(markdown, value string) bool {
	if strings.HasPrefix(value, "# ") || strings.HasPrefix(value, "## ") || strings.HasPrefix(value, "|") {
		return strings.Contains(markdown, value)
	}
	return strings.Contains(markdown, escapeMarkdown(value))
}

func TestMarkdownTablesExposeScopeModulesCoverageFindingsAndTools(t *testing.T) {
	input := sampleReport()
	input.Scope.Targets = []string{"app.example.test"}
	input.Scope.Exclusions = []string{"admin.example.test"}
	input.Scope.Restrictions = &ScopeRestrictions{SubdomainDiscovery: true, AllowPost: true, PostConsent: true}
	checkStarted := testTime().Add(-2 * time.Second)
	checkFinished := testTime().Add(-time.Second)
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-http", ModuleID: "http-analysis", ToolID: "fixture-http", Status: ExecutionPartial,
		Reason: "one route was not tested",
		Checks: []CheckResult{
			{ID: "http-root", Name: "GET /", ModuleID: "http-analysis", Required: true, ConfiguredBudgetMS: 2500, Status: CheckCompleted, EvidenceIDs: []string{"evidence-1"}, StartedAt: &checkStarted, FinishedAt: &checkFinished},
			{ID: "http-private", Name: "GET /private", ModuleID: "http-analysis", Required: true, Status: CheckNotSupported, SkipReason: "authentication fixture unavailable"},
		},
	}}
	input.Tools = []ToolSnapshot{{ToolID: "fixture-http", DisplayName: "Fixture HTTP", DetectedVersion: "2.1.0", VersionDetectionStatus: VersionDetectionDetected, Availability: ToolAvailabilityAvailable, UsageStatus: ToolUsageUsed}}
	var output bytes.Buffer
	if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantBoth, Language: ReportLanguageEnglish}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(): %v", err)
	}
	got := output.String()
	for _, expected := range []string{
		"| Listed target |", "| Exclusion | Reason |", "| Execution ID | Module | Module version | Tool | Tool version | Status | Reason |",
		"| Execution ID | Check ID | Check | Module | Status | Required | Budget (ms) | Started (UTC) | Finished (UTC) | Evidence IDs | Reason |",
		"| execution\\-http | http\\-root | GET / | http\\-analysis | completed | yes | 2500 |",
		"| execution\\-http | http\\-private | GET /private | http\\-analysis | not supported | yes | — |",
		"| Finding ID | Title | Severity | Classification | Affected asset | Evidence IDs |",
		"| Tool | Version | Availability | Use |", "| Time (UTC) | Event | Outcome | Details |",
		"| execution\\-http | http\\-analysis | unknown | fixture\\-http | 2\\.1\\.0 | partial | one route was not tested |",
		"app.example.test", "admin.example.test", "http-root", "http-private", "finding-1", "fixture-http", "subdomain discovery", "POST authorization", "POST operator consent",
		checkStarted.Format(time.RFC3339), checkFinished.Format(time.RFC3339),
	} {
		if !markdownReportContains(got, expected) {
			t.Errorf("report omitted structured table content %q: %s", expected, got)
		}
	}
}

func TestTechnicalMarkdownLinksRepeatedChecksToExactExecutions(t *testing.T) {
	input := Report{GeneratedAt: testTime()}
	for i, suffix := range []string{"primary", "secondary"} {
		evidenceID := "evidence-" + suffix
		input.Evidence = append(input.Evidence, Evidence{ID: evidenceID, Kind: "fixture", SourceTool: "fixture-source", CollectorID: "collector-" + suffix, CollectedAt: testTime().Add(time.Duration(i) * time.Second), Metadata: map[string]any{"rule_id": "configured-rule-" + suffix}})
		input.ModuleExecutions = append(input.ModuleExecutions, ModuleExecution{
			ID: "execution-" + suffix, ModuleID: "http-analysis", ModuleVersion: []string{"1.0.0", "2.0.0"}[i], Status: ExecutionCompleted,
			Checks: []CheckResult{{ID: "metadata", Name: "Response metadata", ModuleID: "http-analysis", Required: true, Status: CheckCompleted, EvidenceIDs: []string{evidenceID}}},
		})
	}
	var output bytes.Buffer
	if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageAll}); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"| execution\\-primary | http\\-analysis | 1\\.0\\.0 |",
		"| execution\\-secondary | http\\-analysis | 2\\.0\\.0 |",
		"| execution\\-primary | metadata | Response metadata | http\\-analysis | completed | yes | — | unknown | unknown | evidence\\-primary |",
		"| execution\\-secondary | metadata | Response metadata | http\\-analysis | completed | yes | — | unknown | unknown | evidence\\-secondary |",
		"| ID выполнения | ID проверки |",
	} {
		if !strings.Contains(output.String(), line) {
			t.Errorf("missing report row %q", line)
		}
	}
	for _, value := range []string{"collector-primary", "collector-secondary", "rule_id=configured-rule-primary", "rule_id=configured-rule-secondary", testTime().Add(time.Second).Format(time.RFC3339)} {
		if !markdownReportContains(output.String(), value) {
			t.Errorf("missing evidence provenance %q", value)
		}
	}
	lines := strings.Split(output.String(), "\n")
	for i := 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "|---") && strings.Count(lines[i], "|") != strings.Count(lines[i-1], "|") {
			t.Errorf("table header and delimiter disagree: %q and %q", lines[i-1], lines[i])
		}
	}
}

func TestTechnicalMarkdownPreservesFindingIdentifiersInBothLanguages(t *testing.T) {
	input := sampleReport()
	score := 5.3
	input.Findings[0].CVE = "CVE-2000-0001"
	input.Findings[0].CWE = "CWE-16"
	input.Findings[0].CVSS = &score
	var output bytes.Buffer
	if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageAll}); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"Identifiers and score", "Идентификаторы и оценка"} {
		if !strings.Contains(output.String(), "**"+label+":** "+escapeMarkdown("CVE=CVE-2000-0001, CWE=CWE-16, CVSS=5.3")) {
			t.Errorf("missing recorded finding identifiers and score for %q", label)
		}
	}
}

func TestMarkdownSensitiveSummaryUsesFingerprintAndRedactsSecrets(t *testing.T) {
	input := Report{GeneratedAt: testTime(), SensitiveEvidence: []SensitiveEvidenceSummary{{
		EvidenceID: "evidence-secret-1", ModuleID: "http-analysis", Experiment: "http-form-check", URL: "https://app.example.test/login?token=private-token-value",
		Field: "password", Category: "credential exposure", Severity: "high",
		FingerprintSHA256: strings.Repeat("a", 64), Recommendation: "Rotate the exposed credential and remove it from the response.",
	}}, Evidence: []Evidence{{
		ID: "evidence-secret-1", Kind: "secret_observation", SourceTool: "fixture-http", Summary: "credential-like response marker",
		Content: "body-only-secret-never-rendered", Metadata: map[string]any{"route": "/login", "method": "POST", "probe_class": "form", "response_summary": "401 Unauthorized"},
	}}}
	var output bytes.Buffer
	if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageEnglish}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(): %v", err)
	}
	got := output.String()
	for _, value := range []string{"evidence-secret-1", "http-analysis", "http-form-check", "credential exposure", "high", strings.Repeat("a", 64), "Rotate the exposed credential", "app.example.test", "method=POST", "probe_class=form", "401 Unauthorized"} {
		if !markdownReportContains(got, value) {
			t.Errorf("technical report omitted safe secret summary field %q: %s", value, got)
		}
	}
	for _, secret := range []string{"/login", "private-token-value", "body-only-secret-never-rendered"} {
		if strings.Contains(got, secret) {
			t.Fatalf("technical report leaked a secret or raw response body %q: %s", secret, got)
		}
	}
	output.Reset()
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "### Sensitive Evidence Summary\n") {
		t.Error("default Markdown omitted the sensitive evidence section")
	}
	for _, value := range []string{"http-form-check", "Rotate the exposed credential", strings.Repeat("a", 64)} {
		if !markdownReportContains(output.String(), value) {
			t.Errorf("default Markdown omitted %q", value)
		}
	}
	output.Reset()
	if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantClient, Language: ReportLanguageRussian}); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"http-analysis", "http-form-check", "высокая"} {
		if !markdownReportContains(output.String(), value) {
			t.Errorf("Russian client report omitted %q", value)
		}
	}
}

func TestMarkdownRejectsInvalidSensitiveSummaryFingerprint(t *testing.T) {
	input := Report{GeneratedAt: testTime(), SensitiveEvidence: []SensitiveEvidenceSummary{{
		EvidenceID: "evidence-secret-1", ModuleID: "http-analysis", Field: "password", Category: "credential exposure", Severity: "high", FingerprintSHA256: "not-a-sha256",
	}}}
	if err := WriteMarkdownWithOptions(&bytes.Buffer{}, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageEnglish}); err == nil {
		t.Fatal("WriteMarkdownWithOptions() accepted an invalid sensitive-value fingerprint")
	}
}

func TestMarkdownUnknownCoverageIsExplicitInRussian(t *testing.T) {
	input := Report{GeneratedAt: testTime()}
	var output bytes.Buffer
	if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantClient, Language: ReportLanguageRussian}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(): %v", err)
	}
	got := output.String()
	for _, expected := range []string{"| Состояние |", "неизвестно", "Покрытие проверок неизвестно", "отсутствие находок не доказывает отсутствие проблем"} {
		if !strings.Contains(got, expected) {
			t.Errorf("Russian report did not disclose unknown coverage %q: %s", expected, got)
		}
	}
}

func TestMarkdownRejectsUnsupportedVariantOrLanguage(t *testing.T) {
	for _, options := range []MarkdownOptions{
		{Variant: "internal", Language: ReportLanguageEnglish},
		{Variant: ReportVariantClient, Language: "fr"},
	} {
		if err := WriteMarkdownWithOptions(&bytes.Buffer{}, Report{GeneratedAt: testTime()}, options); err == nil {
			t.Errorf("WriteMarkdownWithOptions() accepted unsupported options %#v", options)
		}
	}
}

func TestMarkdownOmitsUnknownEvidenceTimestamp(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].CollectedAt = time.Time{}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	if strings.Contains(output.String(), "0001-01-01T00:00:00Z") {
		t.Fatalf("Markdown rendered an unknown timestamp as year 0001: %s", output.String())
	}
}

func TestMarkdownEscapesEvidence(t *testing.T) {
	report := sampleReport()
	report.Evidence[0].Content = `<script>alert(1)</script> **bold** password: hunter2`
	var output bytes.Buffer
	if err := WriteMarkdown(&output, report); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	got := output.String()
	if strings.Contains(got, "<script>") || strings.Contains(got, "**bold**") || strings.Contains(got, "hunter2") {
		t.Fatalf("Markdown report contains unescaped or secret evidence: %q", got)
	}
	if !strings.Contains(got, "&lt;script&gt;") || !strings.Contains(got, `\*\*bold\*\*`) {
		t.Fatalf("Markdown report did not escape evidence: %q", got)
	}
}

func TestMarkdownShowsEvidenceRedactionPolicy(t *testing.T) {
	var output bytes.Buffer
	if err := WriteMarkdown(&output, sampleReport()); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	if !strings.Contains(output.String(), `redaction=credential\-redaction\-v1`) {
		t.Fatalf("Markdown evidence omits its redaction policy: %s", output.String())
	}
}

func TestMarkdownShowsSanitizationMetadataForImportedEvidence(t *testing.T) {
	var imported Report
	const input = `{"generated_at":"2026-11-30T10:00:00Z","evidence":[{"id":"imported-evidence","kind":"http","source_tool":"fixture","collector_id":"fixture-importer","subject_id":"asset-1","source_type":"self_reported","observation_type":"server_header","observed_value":"Server: nginx; Set-Cookie: sid=fixture-import-session","interpretation":"The service claims nginx","upstream_confidence":"10","confidence_class":"verified","verification_status":"verified","summary":"Authorization: Bearer fixture-import-token","content":"password=fixture-import-password","metadata":{"session_id":"fixture-import-session-id"}}]}`
	if err := json.Unmarshal([]byte(input), &imported); err != nil {
		t.Fatalf("decode imported report: %v", err)
	}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, imported); err != nil {
		t.Fatalf("WriteMarkdown(imported): %v", err)
	}
	for _, expected := range []string{`interpretation=The service claims nginx`, `upstream\_confidence=10`, `confidence=self\-reported`, `redaction=credential\-redaction\-v1`} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown omitted imported evidence provenance %q: %s", expected, output.String())
		}
	}
}

func TestMarkdownRedactsCookieAndSessionValuesFromEvidence(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].Content = "Set-Cookie: sid=privatemarkdownsession; HttpOnly"
	input.Evidence[0].Summary = "Synthetic response headers"
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, secret := range []string{"privatemarkdownsession"} {
		if strings.Contains(output.String(), secret) {
			t.Errorf("Markdown report leaked cookie/session value %q: %s", secret, output.String())
		}
	}
	if !strings.Contains(output.String(), "Synthetic response headers") {
		t.Fatalf("Markdown redaction discarded benign evidence summary: %s", output.String())
	}
}

func TestMarkdownReplacesTerminalControlCharacters(t *testing.T) {
	input := sampleReport()
	input.Findings[0].Title = "unsafe\x1b[2J\u009b"
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	got := output.String()
	for _, char := range got {
		if unicode.IsControl(char) && char != '\n' {
			t.Fatalf("Markdown output contains terminal control rune U+%04X: %q", char, got)
		}
	}
	for _, expected := range []string{`unsafe\u001B\[2J\u009B`} {
		if !strings.Contains(got, expected) {
			t.Fatalf("Markdown did not show escaped terminal controls %q: %q", expected, got)
		}
	}
}

func TestMarkdownShowsProvenanceRelationsAndModuleFailures(t *testing.T) {
	input := sampleReport()
	input.Assets[0].Services[0].State = "open"
	input.Relations = []Relation{{
		ID: "relation-1", FromID: "asset-1", ToID: "finding-1", Type: RelationExposes,
		Source: "nmap", Confidence: 0.9, EvidenceIDs: []string{"evidence-1"},
	}}
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-1", ModuleID: "network-inventory", ToolID: "nmap", Status: ExecutionFailedExit,
		Reason: "nmap returned exit code 2", StartedAt: testTime(), CompletedAt: testTime().Add(time.Second),
	}}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	got := output.String()
	for _, value := range []string{"## Execution Overview", "## Execution Errors", "## Evidence References", "nmap", "failed\\_exit", "exit code 2", "The response omitted a security header", "relation\\-1", "443/tcp open https"} {
		if !strings.Contains(got, value) {
			t.Errorf("Markdown report omitted %q: %s", value, got)
		}
	}
}

func TestMarkdownShowsReasonOnCompletedModule(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-optional", ModuleID: "optional-metadata", ToolID: "fixture-tool",
		Status: ExecutionCompleted, Reason: "optional metadata was unavailable",
	}}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	if !strings.Contains(output.String(), "Module optional\\-metadata — completed: optional metadata was unavailable") {
		t.Fatalf("Markdown hid the completed module diagnostic: %s", output.String())
	}
}

func TestMarkdownMakesMissingFindingFieldsExplicit(t *testing.T) {
	input := sampleReport()
	input.Findings[0].Description = "A synthetic issue with evidence intentionally omitted from the finding."
	input.Findings[0].Category = ""
	input.Findings[0].Rationale = ""
	input.Findings[0].Asset = ""
	input.Findings[0].Service = ""
	input.Findings[0].Remediation = ""
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, expected := range []string{
		"Category: unknown", "Severity rationale: not recorded.", "Affected location: unknown",
		"Confidence: unknown", "Evidence IDs: evidence\\-1", "Remediation: not recorded.",
		"Assessment limitations: see Coverage and Limitations.",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown omitted explicit finding field %q: %s", expected, output.String())
		}
	}
}

func TestMarkdownLabelsSelfReportedServiceEvidence(t *testing.T) {
	input := sampleReport()
	input.Assets[0].Services[0].Name = "http"
	input.Assets[0].Services[0].Version = "PHP 7.4.33"
	input.Assets[0].Services[0].ID = "service-1"
	input.Assets[0].Services[0].EvidenceIDs = []string{"evidence-1"}
	input.Assets[0].Services[0].Confidence = 0
	input.Assets[0].Services[0].ConfidenceClass = ConfidenceSelfReported
	input.Assets[0].Services[0].ConfidenceRationale = "The banner may be spoofed."
	input.Assets[0].Services[0].VerificationStatus = VerificationUnverified
	input.Evidence[0].CollectorID = "nmap"
	input.Evidence[0].SubjectID = "service-1"
	input.Evidence[0].SourceType = EvidenceSourceSelfReported
	input.Evidence[0].ObservationType = "service_banner"
	input.Evidence[0].ObservedValue = "PHP 7.4.33"
	input.Evidence[0].Interpretation = "service claims PHP 7.4.33"
	input.Evidence[0].ConfidenceClass = ConfidenceSelfReported
	input.Evidence[0].ConfidenceRationale = "The banner may be spoofed."
	input.Evidence[0].VerificationStatus = VerificationUnverified
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	got := output.String()
	for _, expected := range []string{"self\\-reported", "unverified", "service claims PHP 7\\.4\\.33", "may be spoofed"} {
		if !strings.Contains(got, expected) {
			t.Errorf("Markdown omitted evidence assessment %q: %s", expected, got)
		}
	}
	if strings.Contains(got, "95%") {
		t.Fatalf("self-reported service banner was rendered as high numeric confidence: %s", got)
	}
}

func TestEmptyReportContainsNoFabricatedFinding(t *testing.T) {
	var output bytes.Buffer
	report := Report{GeneratedAt: sampleReport().GeneratedAt}
	if err := WriteMarkdown(&output, report); err != nil {
		t.Fatalf("WriteMarkdown() error = %v", err)
	}
	if !strings.Contains(output.String(), "No findings recorded.") {
		t.Fatalf("empty report does not say findings are absent: %q", output.String())
	}
	if len(report.Findings) != 0 || strings.Contains(output.String(), "Finding-") {
		t.Fatalf("empty report contains a fabricated finding: %#v", report.Findings)
	}
}

func TestMarkdownShowsResumeCompatibilityWarning(t *testing.T) {
	input := Report{GeneratedAt: testTime(), Warnings: []string{"Saved task observations were not reused because the configuration changed."}}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	if !strings.Contains(output.String(), "Warnings:") || !strings.Contains(output.String(), "Saved task observations were not reused") {
		t.Fatalf("Markdown omitted the checkpoint compatibility warning: %s", output.String())
	}
}

func TestMarkdownShowsExternalProcessOutcomeAndParsingStatus(t *testing.T) {
	input := sampleReport()
	input.ModuleExecutions = []ModuleExecution{{
		ID: "execution-nmap", ModuleID: "network-service-audit", ToolID: "nmap", Status: ExecutionFailedTimeout,
		Reason: "tool exceeded the configured timeout", ParsingDurationNS: 250_000, NormalizationDurationNS: 500_000, Processes: []ProcessExecution{{
			ToolID: "nmap", ToolVersion: "7.95", Status: ExecutionFailedTimeout, DurationMS: 1200,
			ConfigurationValidationDurationNS: 250_000, ToolResolutionDurationMS: 4, PreparationDurationMS: 5,
			TimedOut: true, OutputAvailable: true, ParsingStatus: "partial", TerminationReason: "tool exceeded the configured timeout",
		}},
	}}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, expected := range []string{"nmap 7\\.95 failed\\_timeout", "parse 250 µs", "normalize 500 µs", "validate 250 µs", "tool lookup 4 ms", "prepare 5 ms", "parse partial", "output available", "tool exceeded the configured timeout"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown omitted process field %q: %s", expected, output.String())
		}
	}
}

func TestMarkdownShowsCheckCoverageAndIncompleteOutcomes(t *testing.T) {
	input := sampleReport()
	finished := testTime()
	started := finished.Add(-time.Second)
	input.ModuleExecutions = []ModuleExecution{{
		ID: "http-task-1", ModuleID: "http-analysis", Status: ExecutionCancelled, Reason: "scan cancelled after one response",
		Checks: []CheckResult{
			{ID: "http-head-root", Name: "HEAD /", ModuleID: "http-analysis", Required: true, Status: CheckCompleted, StartedAt: &started, FinishedAt: &finished, EvidenceIDs: []string{"evidence-1"}},
			{ID: "http-head-metrics", Name: "HEAD /metrics", ModuleID: "http-analysis", Required: true, Status: CheckTimedOut, ErrorCode: "deadline_exceeded", ErrorMessage: "task deadline expired"},
		},
	}}
	input.ExecutionStatus = ExecutionCancelled
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, expected := range []string{"Execution outcome: **cancelled**", "Overall check coverage: **partial**", "1/2 required checks completed", "HEAD / (http\\-head\\-root)", "completed", "evidence\\-1", "HEAD /metrics (http\\-head\\-metrics)", "timed\\_out", "deadline\\_exceeded"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown omitted check coverage field %q: %s", expected, output.String())
		}
	}
}

func TestMarkdownShowsSanitizedLimitationsAndUnknownCoverage(t *testing.T) {
	var input Report
	const raw = `{"generated_at":"2026-12-03T10:00:00Z","limitations":["Only synthetic loopback target assessed; token=private-limit-token"]}`
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		t.Fatalf("decode report fixture: %v", err)
	}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	got := output.String()
	for _, expected := range []string{"Limitations:", "Only synthetic loopback target assessed", `Per\-check coverage is unknown`, "Overall check coverage: **unknown**"} {
		if !strings.Contains(got, expected) {
			t.Errorf("Markdown omitted limitation %q: %s", expected, got)
		}
	}
	if strings.Contains(got, "private-limit-token") || strings.Contains(strings.ToLower(got), "system is secure") {
		t.Fatalf("Markdown exposed a secret or made a security conclusion: %s", got)
	}
}

func TestMarkdownShowsReproducibilityAndToolUseStatus(t *testing.T) {
	input := sampleReport()
	started := testTime()
	completed := started.Add(time.Second)
	input.ToolVersions = map[string]string{"penta": "test-build", "nmap": "7.95", "module/network-service-audit": "0.1.0"}
	input.Tools = []ToolSnapshot{{
		ToolID: "nmap", DisplayName: "Nmap", DetectedVersion: "7.95", VersionDetectionStatus: VersionDetectionDetected,
		Availability: ToolAvailabilityAvailable, UsageStatus: ToolUsageUsed,
	}}
	input.Reproducibility = Reproducibility{
		EngagementID: "eng-test", AttemptNumber: 2, ScopeReference: "sha256:abc", ProfileReference: "network-service-audit",
		ModuleVersions: map[string]string{"network-service-audit": "0.1.0"}, ConfigurationDigest: strings.Repeat("a", 64),
		ExecutionStartedAt: &started, ExecutionCompletedAt: &completed,
	}
	var output bytes.Buffer
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, expected := range []string{`nmap: 7\.95`, "Nmap", "usage used", `Engagement ID: eng\-test`, "Execution attempt: 2", "Scope reference: sha256:abc", "Started:", "Finished:", "Configuration digest"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown omitted reproducibility value %q: %s", expected, output.String())
		}
	}
}

func TestMarkdownShowsAuthorizedScopeRestrictions(t *testing.T) {
	input := sampleReport()
	input.Scope.Restrictions = &ScopeRestrictions{
		Passive: true, ActiveScanning: true, SubdomainDiscovery: true, AllowPost: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 8,
		AllowedPorts: []int{80, 443}, AllowedMethods: []string{"GET", "HEAD"}, AllowedCategories: []string{"http", "tls"},
		TimeWindows: []ScopeTimeWindow{{Start: "09:00", End: "17:00"}},
	}
	var output strings.Builder
	if err := WriteMarkdown(&output, input); err != nil {
		t.Fatalf("WriteMarkdown(): %v", err)
	}
	for _, expected := range []string{
		"Authorized restrictions:", "Maximum rate: 4 requests/s; concurrency: 2; hosts: 8",
		"Allowed ports: 80, 443", "Allowed methods: GET, HEAD", "Allowed categories: http, tls",
		"Authorized time window: 09:00–17:00", "Subdomain discovery: true; POST authorization: true; POST operator consent: false",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown scope omitted %q: %s", expected, output.String())
		}
	}
}

func sampleReport() Report {
	return Report{
		ID:                 "scan-2026-11-30-1",
		Title:              "Authorized web audit",
		Summary:            "One HTTPS endpoint was inventoried.",
		GeneratedAt:        testTime(),
		Scope:              AuditScope{Engagement: "lab", Targets: []string{"example.org"}},
		Methodology:        []string{"Passive DNS", "TLS handshake authorized on port 443"},
		Assets:             []Asset{{ID: "asset-1", Type: "website", Name: "Example", Address: "example.org", Source: "http-analysis", Confidence: 0.9, EvidenceIDs: []string{"evidence-1"}, Services: []Service{{Port: 443, Protocol: "tcp", Name: "https"}}}},
		Findings:           []Finding{{ID: "finding-1", Title: "Missing header", Category: "web", Severity: "low", Asset: "example.org", SourceTool: "http-analysis", Rationale: "The response omitted a security header.", EvidenceID: "evidence-1", EvidenceIDs: []string{"evidence-1"}, Confidence: 0.9, Status: "open"}},
		Evidence:           []Evidence{{ID: "evidence-1", Kind: "http-metadata", SourceTool: "penta", Content: "server: example", Summary: "HTTP response headers", CollectedAt: testTime()}},
		Recommendations:    []string{"Review the response security headers."},
		RemediationRoadmap: []RoadmapItem{{Priority: "low", Action: "Add the header after compatibility review."}},
		RetestResults:      []RetestResult{{FindingID: "finding-1", Status: "not-run"}},
		ToolVersions:       map[string]string{"penta": "dev"},
		Appendix:           []string{"Scope file: scope.yaml"},
	}
}

func testTime() time.Time {
	return time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
}

func TestLocalizedExecutionStatusesAndRate(t *testing.T) {
	input := sampleReport()
	input.Scope.Restrictions = &ScopeRestrictions{MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1}
	input.ModuleExecutions = []ModuleExecution{{ID: "fixture", ModuleID: "local", Status: ExecutionSkippedMissingTool, Reason: "fixture"}}
	var b bytes.Buffer
	if err := WriteMarkdownWithOptions(&b, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageAll}); err != nil {
		t.Fatal(err)
	}
	for _, phrase := range []string{"2 запр/с", "2 requests/s", "пропущено — инструмент отсутствует", "skipped — missing tool"} {
		if !markdownReportContains(b.String(), phrase) {
			t.Errorf("missing %q", phrase)
		}
	}
	for _, status := range []ExecutionStatus{ExecutionSkippedConfiguration, ExecutionSkippedMissingTool, ExecutionSkippedUnverifiedTool, ExecutionDeniedScope, ExecutionFailedStart, ExecutionFailedTimeout} {
		if localizedStatus(string(status), labelsFor(ReportLanguageRussian)) == string(status) {
			t.Errorf("untranslated %s", status)
		}
	}
}

func TestRunBudgetPauseWarningIsLocalized(t *testing.T) {
	input := sampleReport()
	input.Warnings = []string{"Overall run budget expired; incomplete tasks were preserved for resume."}
	var output bytes.Buffer
	if err := WriteMarkdownWithOptions(&output, input, MarkdownOptions{Variant: ReportVariantClient, Language: ReportLanguageRussian}); err != nil {
		t.Fatalf("WriteMarkdownWithOptions(): %v", err)
	}
	if strings.Contains(output.String(), input.Warnings[0]) || !strings.Contains(output.String(), "Общий лимит времени истёк; незавершённые задачи сохранены для продолжения аудита") {
		t.Fatalf("run-budget warning was not rendered in Russian: %s", output.String())
	}
}

func TestTechnicalReportSeparatesExecutionStatusFromCoverage(t *testing.T) {
	input := sampleReport()
	input.ExecutionStatus = ExecutionCancelled
	input.ModuleExecutions = []ModuleExecution{{ID: "module", ModuleID: "fixture", Status: ExecutionCompleted,
		Checks: []CheckResult{{ID: "check", Name: "Fixture check", ModuleID: "fixture", Required: true, Status: CheckCompleted}},
	}}
	var out bytes.Buffer
	if err := WriteMarkdownWithOptions(&out, input, MarkdownOptions{Variant: ReportVariantTechnical, Language: ReportLanguageAll}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| Execution status | cancelled |", "| Состояние выполнения | отменено |",
		"| full | 1 | 1 | 1 |", "| полное | 1 | 1 | 1 |", "## Methodology", "## Методология",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("technical report omitted %q", want)
		}
	}
}

func TestReportAttemptTimeline(t *testing.T) {
	start := testTime()
	end := start.Add(time.Second)
	input := Report{GeneratedAt: end, ExecutionStatus: ExecutionPartial, Reproducibility: Reproducibility{
		AttemptNumber: 2, ExecutionStartedAt: &start, ExecutionCompletedAt: &end,
	}, ModuleExecutions: []ModuleExecution{{
		ID: "event", ModuleID: "fixture", Status: ExecutionPartial, Reason: "partial fixture", StartedAt: start, CompletedAt: end,
		Checks: []CheckResult{{ID: "item", Name: "example", ModuleID: "fixture", Status: CheckCompleted, StartedAt: &start, FinishedAt: &end}},
	}}}
	for _, variant := range []ReportVariant{ReportVariantClient, ReportVariantTechnical, ReportVariantBoth} {
		var out bytes.Buffer
		if err := WriteMarkdownWithOptions(&out, input, MarkdownOptions{Variant: variant, Language: ReportLanguageAll}); err != nil {
			t.Fatal(err)
		}
		doc := out.String()
		for _, want := range []string{"Attempt: 2", "Попытка: 2", "audit started | —", "module started | —", "check started | —", "Аудит начат | —", "Проверка начата | —", "Модуль запущен | —"} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s lacks %q", variant, want)
			}
		}
		previous := -1
		for _, event := range []string{"check finished |", "module finished |", "audit finished |", "report generated |"} {
			pos := strings.Index(doc, event)
			if pos <= previous {
				t.Errorf("%s misplaced %s", variant, event)
			}
			previous = pos
		}
	}
}
