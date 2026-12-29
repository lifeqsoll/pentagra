package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"penta/internal/audit"
	"penta/internal/authprofile"
	"penta/internal/modules"
	"penta/internal/report"
	"penta/internal/requestgate"
	"penta/internal/scanner"
	"penta/internal/scanner/adapters/dns"
	dnsauditadapter "penta/internal/scanner/adapters/dnsaudit"
	"penta/internal/scanner/adapters/email"
	httpadapter "penta/internal/scanner/adapters/http"
	localadapter "penta/internal/scanner/adapters/local"
	mongodbadapter "penta/internal/scanner/adapters/mongodb"
	mysqladapter "penta/internal/scanner/adapters/mysql"
	"penta/internal/scanner/adapters/nmap"
	"penta/internal/scanner/adapters/nuclei"
	postgresadapter "penta/internal/scanner/adapters/postgres"
	proxyvpnadapter "penta/internal/scanner/adapters/proxyvpn"
	serviceapiadapter "penta/internal/scanner/adapters/serviceapi"
	tlsadapter "penta/internal/scanner/adapters/tls"
	webdiscoveryadapter "penta/internal/scanner/adapters/webdiscovery"
	webvalidationadapter "penta/internal/scanner/adapters/webvalidation"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/storage"
	"penta/internal/target"
	builtinmodules "penta/modules"
)

const maxScanTargetFile = 1 << 20

const (
	defaultBlackboxRunBudget = 90 * time.Minute
	maxBlackboxRunBudget     = 180 * time.Minute
	runBudgetExpiredWarning  = "Overall run budget expired; incomplete tasks were preserved for resume."
	parentDeadlineWarning    = "The calling session reached its deadline; incomplete tasks were preserved for resume."
)

var errRunBudgetExpired = errors.New("overall run budget expired")

func resolveBlackboxRunBudget(profileID string, requested time.Duration, changed bool) (time.Duration, error) {
	if profileID != "blackbox-full" {
		if changed {
			return 0, errors.New("--run-budget is currently available only for the blackbox-full profile")
		}
		return 0, nil
	}
	if requested < defaultBlackboxRunBudget || requested > maxBlackboxRunBudget {
		return 0, fmt.Errorf("--run-budget must be between %s and %s", defaultBlackboxRunBudget, maxBlackboxRunBudget)
	}
	return requested, nil
}

func scanRunContext(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if budget <= 0 {
		return parent, func() {}
	}
	return context.WithTimeoutCause(parent, budget, errRunBudgetExpired)
}

func durationMilliseconds(duration time.Duration) int64 {
	if duration <= 0 {
		return 0
	}
	return duration.Milliseconds()
}

func incompleteTaskCount(plan scanner.Plan, results map[string]scanner.TaskResult) int {
	incomplete := 0
	for _, task := range plan.Tasks {
		result, ok := results[task.ID]
		if !ok || result.Status != report.ExecutionCompleted {
			incomplete++
		}
	}
	return incomplete
}

func resumeEligibleTaskCount(plan scanner.Plan, results map[string]scanner.TaskResult) int {
	eligible := 0
	for _, task := range plan.Tasks {
		if task.InitialStatus != "" {
			continue
		}
		result, ok := results[task.ID]
		if !ok || result.Status != report.ExecutionCompleted {
			eligible++
		}
	}
	return eligible
}

func estimateResumeWork(plan scanner.Plan, results map[string]scanner.TaskResult) scanner.PlanWorkEstimate {
	queued := plan
	queued.Tasks = make([]scanner.Task, 0, resumeEligibleTaskCount(plan, results))
	for _, task := range plan.Tasks {
		if task.InitialStatus != "" {
			continue
		}
		result, ok := results[task.ID]
		if !ok || result.Status != report.ExecutionCompleted {
			queued.Tasks = append(queued.Tasks, task)
		}
	}
	return scanner.EstimatePlanWork(queued, scanner.SchedulerLimits{})
}

func statusAfterRunBudgetExpiry(plan scanner.Plan, results map[string]scanner.TaskResult) string {
	if incompleteTaskCount(plan, results) == 0 {
		return "completed"
	}
	if resumeEligibleTaskCount(plan, results) > 0 {
		return "paused"
	}
	return "partial"
}

func recordDeadlineContinuation(finalReport *report.Report, cause error, runBudget time.Duration, estimate scanner.PlanWorkEstimate) {
	if estimate.RunnableTasks <= 0 {
		return
	}
	continuation := &report.AuditContinuation{
		Reason: report.ContinuationParentDeadline, RemainingTasks: estimate.RunnableTasks,
		TaskTimeoutSum: estimate.TaskTimeoutEnvelope, TasksWithoutTimeout: estimate.UnbudgetedTasks,
		AdapterRequestVolumeUnknown: estimate.AdapterRequestVolumeUnknown, AdditionalWorkUnknown: estimate.DynamicTasksUnknown,
	}
	warning := parentDeadlineWarning
	if errors.Is(cause, errRunBudgetExpired) {
		continuation.Reason = report.ContinuationRunBudgetExpired
		continuation.RunBudget = runBudget
		warning = runBudgetExpiredWarning
	}
	finalReport.ExecutionStatus = report.ExecutionPartial
	finalReport.Continuation = continuation
	finalReport.Warnings = appendUniqueStrings(finalReport.Warnings, warning)
}

type scanDependencies struct {
	Adapters                func(workspace string) (map[string]scanner.Adapter, error)
	OpenStore               func(path string) (*storage.Store, error)
	NewScanID               func() (string, error)
	AppVersion              string
	AuthProfile             *authprofile.Profile
	CredentialLookup        func(string) (string, bool)
	PostgresStartupUser     string
	PostgresStartupDatabase string
	PostgresCredentials     *audit.PostgresCredentials
}

func bindAuthProfile(plan *scanner.Plan, profile *authprofile.Profile) error {
	if plan == nil {
		return errors.New("auth-profile binding requires a scan plan")
	}
	plan.AuthProfileID = ""
	plan.AuthProfileFingerprint = ""
	plan.AuthActors = nil
	plan.AuthFunctionAccess = nil
	if profile == nil {
		return nil
	}
	if plan.ProfileID != "blackbox-full" {
		return errors.New("auth-profile is currently supported only by the blackbox-full profile")
	}
	fingerprint, err := profile.Fingerprint()
	if err != nil {
		return errors.New("auth-profile configuration is invalid")
	}
	plan.AuthProfileID = profile.ID
	plan.AuthProfileFingerprint = fingerprint
	plan.AuthActors = make([]scanner.AuthActor, 0, len(profile.Actors))
	for _, actor := range profile.Actors {
		plan.AuthActors = append(plan.AuthActors, scanner.AuthActor{ID: actor.ID, Role: actor.Role, Type: actor.Auth.Type})
	}
	sort.Slice(plan.AuthActors, func(i, j int) bool { return plan.AuthActors[i].ID < plan.AuthActors[j].ID })
	for _, expectation := range profile.FunctionAccess {
		plan.AuthFunctionAccess = append(plan.AuthFunctionAccess, scanner.AuthFunctionExpectation{
			Path: expectation.Path, Method: expectation.Method,
			AllowRoles: append([]string(nil), expectation.AllowRoles...), DenyRoles: append([]string(nil), expectation.DenyRoles...),
		})
	}
	return nil
}

func validateResumeAuthProfile(stored scanner.Plan, profile *authprofile.Profile) error {
	if stored.AuthProfileID == "" {
		if profile != nil {
			return errors.New("saved scan has no auth-profile; start a separate audit to add test actors")
		}
		return nil
	}
	if profile == nil || profile.ID != stored.AuthProfileID {
		return errors.New("resume requires the same auth-profile ID that was used by the saved scan")
	}
	current := scanner.Plan{ProfileID: stored.ProfileID}
	if err := bindAuthProfile(&current, profile); err != nil {
		return err
	}
	if stored.AuthProfileFingerprint == "" || current.AuthProfileFingerprint != stored.AuthProfileFingerprint {
		return errors.New("resume auth-profile origin, actor configuration, or credential reference changed")
	}
	if len(current.AuthActors) != len(stored.AuthActors) {
		return errors.New("resume auth-profile actor aliases, roles, or authentication types changed")
	}
	for index := range current.AuthActors {
		if current.AuthActors[index] != stored.AuthActors[index] {
			return errors.New("resume auth-profile actor aliases, roles, or authentication types changed")
		}
	}
	return nil
}

func loadAuthProfileForRun(path string) (*authprofile.Profile, func(string) (string, bool), error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, nil
	}
	profile, err := authprofile.Load(path)
	if err != nil {
		return nil, nil, err
	}
	if err := profile.ValidateSecretReferences(os.LookupEnv); err != nil {
		return nil, nil, err
	}
	return &profile, os.LookupEnv, nil
}

func newScanCommandWithDependencies(dependencies scanDependencies) *cobra.Command {
	var targetInputs []string
	var targetFile, profileID, scopeFile, outputPath, authProfileFile string
	var modulesToRun, excludedModules, portInputs, postRouteInputs []string
	var dkimSelectors []string
	var axfrZone string
	var preset string
	pgUser, pgDatabase, pgPasswordEnv := os.Getenv("PGUSER"), os.Getenv("PGDATABASE"), "PGPASSWORD"
	var threads, rate int
	var timeout time.Duration
	runBudget := defaultBlackboxRunBudget
	var dryRun, localMode, ackAuthorized, postConsent, jsonOutput bool
	command := &cobra.Command{
		Use:   "scan",
		Short: "Run an authorized profile through the planner and adapters",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(profileID) == "" {
				return errors.New("scan requires --profile")
			}
			dependencies.AuthProfile = nil
			dependencies.CredentialLookup = nil
			if strings.TrimSpace(authProfileFile) != "" {
				if profileID != "blackbox-full" {
					return errors.New("--auth-profile is currently supported only by the blackbox-full profile")
				}
				profile, lookup, err := loadAuthProfileForRun(authProfileFile)
				if err != nil {
					return err
				}
				dependencies.AuthProfile, dependencies.CredentialLookup = profile, lookup
			}
			selectedRunBudget, err := resolveBlackboxRunBudget(profileID, runBudget, cmd.Flags().Changed("run-budget"))
			if err != nil {
				return err
			}
			if profileID == "postgresql" {
				configured, err := configurePostgresRuntime(dependencies, pgUser, pgDatabase, pgPasswordEnv, !dryRun, os.Getenv)
				if err != nil {
					return err
				}
				dependencies = configured
			}
			return runOrchestratedScan(cmd, dependencies, profileID, localMode, targetInputs, targetFile, modulesToRun, excludedModules, portInputs, preset, threads, rate, timeout, selectedRunBudget, dryRun, scopeFile, ackAuthorized, jsonOutput, outputPath, dkimSelectors, axfrZone)
		},
	}
	command.Flags().StringVarP(&profileID, "profile", "p", "", "Profile from the built-in catalog")
	command.Flags().StringArrayVarP(&targetInputs, "target", "t", nil, "Target: domain, IP address, CIDR, or URL; repeat to add targets")
	command.Flags().StringVar(&targetFile, "target-file", "", "Read one target per line from a file")
	command.Flags().StringVarP(&scopeFile, "scope", "s", "", "Path to the YAML authorization scope file")
	command.Flags().StringVar(&authProfileFile, "auth-profile", "", "Private test-account profile for authenticated read-only checks")
	command.Flags().StringArrayVar(&modulesToRun, "modules", nil, "Module to include; repeat to add modules")
	command.Flags().StringArrayVar(&excludedModules, "exclude", nil, "Module to exclude; repeat to add modules")
	command.Flags().StringVar(&preset, "preset", "", "Execution preset: passive, standard, or deep")
	command.Flags().IntVar(&threads, "threads", 0, "Maximum task concurrency; cannot exceed the scope limit")
	command.Flags().IntVar(&rate, "rate", 0, "Maximum request rate; cannot exceed the scope limit")
	command.Flags().DurationVar(&timeout, "timeout", 0, "Maximum task timeout; cannot exceed the module limit")
	command.Flags().DurationVar(&runBudget, "run-budget", defaultBlackboxRunBudget, "Overall blackbox-full run budget (90m to 180m); resumes use a fresh budget")
	command.Flags().StringArrayVar(&portInputs, "ports", nil, "TCP ports or ranges, for example 80,443,8000-8010")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "Validate and print the plan without running adapters or creating a scan record")
	command.Flags().BoolVar(&localMode, "local", false, "Run a local read-only profile against the local host")
	command.Flags().BoolVar(&ackAuthorized, "ack-authorized", false, "Confirm authorization for every listed target")
	command.Flags().BoolVar(&postConsent, "allow-post", false, "Confirm separately authorized non-destructive POST checks for this run")
	command.Flags().StringArrayVar(&postRouteInputs, "allow-post-route", nil, "Approve this exact discovered POST path for marker checks; repeat after reviewing discovery")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	command.Flags().StringVar(&outputPath, "output", "", "Atomically save a JSON report inside the workspace")
	command.Flags().StringArrayVar(&dkimSelectors, "dkim-selector", nil, "Explicit DKIM selector to query; may be repeated, selector discovery is not performed")
	command.Flags().StringVar(&axfrZone, "axfr-zone", "", "One explicitly authorized DNS zone for the opt-in dns-zone-transfer module")
	command.Flags().StringVar(&pgUser, "pg-user", pgUser, "Explicit PostgreSQL role for startup metadata and the read-only audit; defaults to PGUSER")
	command.Flags().StringVar(&pgDatabase, "pg-database", pgDatabase, "Explicit PostgreSQL database for startup metadata and the read-only audit; defaults to PGDATABASE")
	command.Flags().StringVar(&pgPasswordEnv, "pg-password-env", pgPasswordEnv, "Environment variable containing the PostgreSQL password; its value is never persisted")
	return command
}

func runOrchestratedScan(cmd *cobra.Command, dependencies scanDependencies, profileID string, localMode bool, targetInputs []string, targetFile string, include, exclude, portInputs []string, preset string, threads, rate int, timeout, runBudget time.Duration, dryRun bool, scopeFile string, ackAuthorized, jsonOutput bool, outputPath string, dkimSelectors []string, axfrZone string) error {
	if profileID == "" {
		return errors.New("orchestrated scan requires --profile")
	}
	if scopeFile == "" {
		return errors.New("scan requires --scope with an explicit authorization scope")
	}
	if !ackAuthorized {
		return errors.New("scan requires --ack-authorized to confirm authorization for the listed targets")
	}
	if threads < 0 || threads > 64 {
		return errors.New("--threads must be between 1 and 64 when specified")
	}
	if rate < 0 || rate > 1000 {
		return errors.New("--rate must be between 1 and 1000 when specified")
	}
	if timeout < 0 {
		return errors.New("--timeout must be positive when specified")
	}
	if localMode && !supportsLocalPlannerProfile(profileID) {
		return fmt.Errorf("profile %q does not support --local planner execution", profileID)
	}
	if localMode && targetFile != "" {
		return errors.New("--local cannot be combined with --target-file")
	}
	if cmd.Flags().Changed("threads") && threads == 0 || cmd.Flags().Changed("rate") && rate == 0 || cmd.Flags().Changed("timeout") && timeout == 0 {
		return errors.New("--threads, --rate, and --timeout must be positive when specified")
	}
	inputs := append([]string(nil), targetInputs...)
	if targetFile != "" {
		content, err := readBoundedFile(targetFile, maxScanTargetFile)
		if err != nil {
			return fmt.Errorf("read target file: %w", err)
		}
		inputs = append(inputs, string(content))
	}
	if localMode && len(inputs) == 0 {
		inputs = []string{"local"}
	}
	if len(inputs) == 0 {
		return errors.New("orchestrated scan requires --target or --target-file")
	}
	parsedTargets, err := target.Parse(strings.Join(inputs, "\n"))
	if err != nil {
		return fmt.Errorf("parse targets: %w", err)
	}
	if localMode {
		if len(parsedTargets) != 1 || parsedTargets[0].Kind != target.KindLocal {
			return errors.New("--local planner mode requires exactly the local target; do not combine it with network targets")
		}
	} else {
		for _, parsedTarget := range parsedTargets {
			if parsedTarget.Kind == target.KindLocal {
				return errors.New("local planner targets require --local")
			}
		}
	}
	portSelection, err := parsePortSelection(portInputs)
	if err != nil {
		return err
	}
	currentScope, safeScopeYAML, err := readScopeDocument(scopeFile)
	if err != nil {
		return err
	}
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		return fmt.Errorf("load module registry: %w", err)
	}
	postConsent, _ := cmd.Flags().GetBool("allow-post")
	postRouteInputs, _ := cmd.Flags().GetStringArray("allow-post-route")
	if profileID == "blackbox-full" && (postConsent || len(postRouteInputs) > 0) {
		return errors.New("blackbox-full POST confirmation is available only through resume after route discovery and review")
	}
	postRouteApprovals, err := validatePOSTRouteApprovalsForInvocation(profileID, postConsent, postRouteInputs)
	if err != nil {
		return err
	}
	plan, err := scanner.BuildPlanWithPortsAndConsent(profileID, include, exclude, preset, parsedTargets, currentScope, registry, portSelection, postConsent)
	if err != nil {
		return fmt.Errorf("build scan plan: %w", err)
	}
	plan.PostRouteApprovals = postRouteApprovals
	if err := bindAuthProfile(&plan, dependencies.AuthProfile); err != nil {
		return err
	}
	applyProfileCoverageNotes(&plan)
	plan.EngagementName = security.Redact(currentScope.Engagement.Name)
	if err := applyDNSOptions(&plan, dkimSelectors, axfrZone); err != nil {
		return err
	}
	applyRequestedTimeout(&plan, timeout)
	applyRequestedLimits(&plan, threads, rate)
	if dryRun {
		return writeScanScopePreview(cmd.OutOrStdout(), plan, safeScopeYAML, runBudget)
	}
	root, err := workspaceRoot()
	if err != nil {
		return fmt.Errorf("resolve workspace: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve workspace: %w", err)
	}
	var adapters map[string]scanner.Adapter
	if requiresAdapters(plan) {
		adapters, err = buildScanAdapters(dependencies, root)
		if err != nil {
			return fmt.Errorf("scan preflight: initialize Tool Manager adapters: %w", err)
		}
		if err := validatePlanAdapters(plan, adapters); err != nil {
			return fmt.Errorf("scan preflight: %w", err)
		}
	}
	store, err := openScanStore(dependencies, root)
	if err != nil {
		return err
	}
	defer store.Close()
	scanID, err := newScanID(dependencies)
	if err != nil {
		return err
	}
	engagementName := security.Redact(currentScope.Engagement.Name)
	engagementID := "eng-" + shortHash(strings.ToLower(engagementName))
	plan.EngagementID = engagementID
	plan.ExecutionAttempt = 1
	plan.ScopeReference = scopeReference(safeScopeYAML)
	plan = scopeTaskIDs(plan, scanID)
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("encode scan plan: %w", err)
	}
	modulesJSON := uniqueStrings(include)
	record := storage.ScanRecord{
		ID: scanID, EngagementID: engagementID, EngagementName: engagementName,
		ProfileID: profileID, Preset: plan.Preset, Status: "running", ScopeYAML: safeScopeYAML,
		Targets: targetLabels(plan.Targets), Modules: modulesJSON, PlanJSON: planJSON,
		ScopeReference: plan.ScopeReference, ConfigurationDigest: scanConfigurationDigest(plan), SchemaVersion: report.ReportSchemaVersion,
		StartedAt: time.Now().UTC(),
	}
	if err := store.CreateScan(cmd.Context(), record); err != nil {
		return fmt.Errorf("create scan %s record: %w", scanID, err)
	}
	results := make(map[string]scanner.TaskResult)
	runCtx, cancelRun := scanRunContext(cmd.Context(), runBudget)
	defer cancelRun()
	finalizationBudget := newScanFinalizationBudget(cmd.Context())
	defer finalizationBudget.Close()
	checkpointPersistence, persistErr := scheduleAndPersist(runCtx, finalizationBudget, store, scanID, engagementID, plan.ExecutionAttempt, plan, adapters, scanner.SchedulerLimits{Concurrency: threads, Rate: rate}, results, dependencies.AppVersion)
	plan, adaptivePersistence, adaptiveErr := runAdaptiveWebStages(runCtx, finalizationBudget, store, scanID, engagementID, plan.ExecutionAttempt, plan, adapters, scanner.SchedulerLimits{Concurrency: threads, Rate: rate}, results, dependencies.AppVersion)
	checkpointPersistence += adaptivePersistence
	persistErr = errors.Join(persistErr, adaptiveErr)
	finalizationStarted := time.Now()
	status := scanStatus(runCtx, results)
	incompleteTasks := incompleteTaskCount(plan, results)
	resumableTasks := resumeEligibleTaskCount(plan, results)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		status = statusAfterRunBudgetExpiry(plan, results)
	}
	finalReport := buildScanReport(scanID, profileID, plan, results, dependencies.AppVersion)
	var continuationEstimate *scanner.PlanWorkEstimate
	if status == "paused" {
		estimate := estimateResumeWork(plan, results)
		recordDeadlineContinuation(&finalReport, context.Cause(runCtx), runBudget, estimate)
		continuationEstimate = &estimate
	}
	summary := scanSummary{Status: status, TaskCount: len(plan.Tasks), ResultCount: len(results), IncompleteTaskCount: incompleteTasks, ResumeEligibleTaskCount: resumableTasks, RunBudgetMS: durationMilliseconds(runBudget), ContinuationEstimate: continuationEstimate}
	persistErr = errors.Join(persistErr, finalizeScanReport(finalizationBudget, store, scanID, engagementID, status, summary, checkpointPersistence, finalizationStarted, finalReport))
	if persistErr != nil {
		return fmt.Errorf("scan %s: persist progress: %w", scanID, persistErr)
	}
	return writeScanResultWithResumeNotice(cmd, finalReport, outputPath, jsonOutput, status, resumableTasks, continuationEstimate)
}

func supportsLocalPlannerProfile(profileID string) bool {
	switch profileID {
	case "linux-vps", "internal-network", "vpn", "proxy-infrastructure", "proxy-vpn":
		return true
	default:
		return false
	}
}

func validatePOSTRouteApprovalsForInvocation(profileID string, postConsent bool, rawRoutes []string) ([]string, error) {
	if len(rawRoutes) > 0 && profileID != "blackbox-full" {
		return nil, errors.New("--allow-post-route is currently supported only by the blackbox-full profile")
	}
	if len(rawRoutes) > 0 && !postConsent {
		return nil, errors.New("--allow-post-route requires --allow-post for the current scan or resume")
	}
	if profileID == "blackbox-full" && postConsent && len(rawRoutes) == 0 {
		return nil, errors.New("blackbox-full --allow-post requires at least one exact --allow-post-route path; discover routes first, review them, then resume with both flags")
	}
	approved, err := scanner.NormalizePOSTRouteApprovals(rawRoutes)
	if err != nil {
		return nil, fmt.Errorf("validate --allow-post-route: %w", err)
	}
	return approved, nil
}

func newResumeCommand() *cobra.Command {
	return newResumeCommandWithDependencies(scanDependencies{})
}

func newResumeCommandWithDependencies(dependencies scanDependencies) *cobra.Command {
	var scopeFile, outputPath, authProfileFile string
	var postRouteInputs []string
	pgUser, pgDatabase, pgPasswordEnv := os.Getenv("PGUSER"), os.Getenv("PGDATABASE"), "PGPASSWORD"
	var threads, rate int
	var timeout time.Duration
	runBudget := defaultBlackboxRunBudget
	var ackAuthorized, postConsent, jsonOutput bool
	command := &cobra.Command{
		Use:   "resume SCAN_ID",
		Short: "Resume incomplete tasks in a saved scan",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if scopeFile == "" {
				return errors.New("resume requires --scope with the current authorization scope")
			}
			if !ackAuthorized {
				return errors.New("resume requires --ack-authorized to confirm current authorization")
			}
			if threads < 0 || threads > 64 || rate < 0 || rate > 1000 || timeout < 0 {
				return errors.New("resume limits must be positive and within supported bounds")
			}
			if cmd.Flags().Changed("threads") && threads == 0 || cmd.Flags().Changed("rate") && rate == 0 || cmd.Flags().Changed("timeout") && timeout == 0 {
				return errors.New("resume --threads, --rate, and --timeout must be positive when specified")
			}
			if cmd.Flags().Changed("run-budget") && (runBudget < defaultBlackboxRunBudget || runBudget > maxBlackboxRunBudget) {
				return fmt.Errorf("resume --run-budget must be between %s and %s", defaultBlackboxRunBudget, maxBlackboxRunBudget)
			}
			dependencies.AuthProfile = nil
			dependencies.CredentialLookup = nil
			if strings.TrimSpace(authProfileFile) != "" {
				profile, lookup, err := loadAuthProfileForRun(authProfileFile)
				if err != nil {
					return err
				}
				dependencies.AuthProfile, dependencies.CredentialLookup = profile, lookup
			}
			configured, err := configurePostgresRuntime(dependencies, pgUser, pgDatabase, pgPasswordEnv, true, os.Getenv)
			if err != nil {
				return err
			}
			dependencies = configured
			return resumeScan(cmd, dependencies, args[0], scopeFile, threads, rate, timeout, runBudget, cmd.Flags().Changed("run-budget"), jsonOutput, outputPath)
		},
	}
	command.Flags().StringVarP(&scopeFile, "scope", "s", "", "Path to the current YAML authorization scope file")
	command.Flags().StringVar(&authProfileFile, "auth-profile", "", "Same private test-account profile used by the saved scan")
	command.Flags().BoolVar(&ackAuthorized, "ack-authorized", false, "Confirm current authorization for the saved targets")
	command.Flags().BoolVar(&postConsent, "allow-post", false, "Confirm separately authorized non-destructive POST checks for this resume run")
	command.Flags().StringArrayVar(&postRouteInputs, "allow-post-route", nil, "Approve this exact discovered POST path for marker checks; repeat after reviewing discovery")
	command.Flags().IntVar(&threads, "threads", 0, "Maximum concurrency; cannot exceed either scope limit")
	command.Flags().IntVar(&rate, "rate", 0, "Maximum request rate; cannot exceed either scope limit")
	command.Flags().DurationVar(&timeout, "timeout", 0, "Task timeout; cannot exceed the saved limit")
	command.Flags().DurationVar(&runBudget, "run-budget", defaultBlackboxRunBudget, "Overall blackbox-full resume budget (90m to 180m)")
	command.Flags().StringVar(&pgUser, "pg-user", pgUser, "Explicit PostgreSQL role for passwordless startup metadata and the read-only audit")
	command.Flags().StringVar(&pgDatabase, "pg-database", pgDatabase, "Explicit PostgreSQL database for startup metadata and the read-only audit")
	command.Flags().StringVar(&pgPasswordEnv, "pg-password-env", pgPasswordEnv, "Environment variable containing the PostgreSQL password; its value is never persisted")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	command.Flags().StringVar(&outputPath, "output", "", "Atomically save a JSON report inside the workspace")
	return command
}

func resumeScan(cmd *cobra.Command, dependencies scanDependencies, scanID, scopeFile string, threads, rate int, timeout, requestedRunBudget time.Duration, runBudgetChanged, jsonOutput bool, outputPath string) error {
	currentScope, currentScopeYAML, err := readScopeDocument(scopeFile)
	if err != nil {
		return err
	}
	root, err := workspaceRoot()
	if err != nil {
		return fmt.Errorf("resolve workspace: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve workspace: %w", err)
	}
	store, err := openScanStore(dependencies, root)
	if err != nil {
		return err
	}
	defer store.Close()
	saved, err := store.GetScan(cmd.Context(), scanID)
	if err != nil {
		return fmt.Errorf("load scan %q: %w", scanID, err)
	}
	runBudget, err := resolveBlackboxRunBudget(saved.ProfileID, requestedRunBudget, runBudgetChanged)
	if err != nil {
		return err
	}
	var savedScope scope.Scope
	if savedScope, err = scope.Parse(strings.NewReader(saved.ScopeYAML)); err != nil {
		return fmt.Errorf("saved scan scope is invalid: %w", err)
	}
	var storedPlan scanner.Plan
	if err := json.Unmarshal(saved.PlanJSON, &storedPlan); err != nil {
		return fmt.Errorf("saved scan plan is invalid: %w", err)
	}
	if storedPlan.ProfileID != saved.ProfileID || storedPlan.Preset != saved.Preset ||
		(!sameStrings(saved.Targets, targetLabels(storedPlan.Targets)) && !sameStrings(saved.Targets, legacyTargetLabels(storedPlan.Targets))) ||
		!sameStrings(saved.Modules, uniqueStrings(storedPlan.IncludeModules)) {
		return errors.New("saved scan metadata does not match its validated plan")
	}
	if err := validateResumeAuthProfile(storedPlan, dependencies.AuthProfile); err != nil {
		return err
	}
	if storedPlan.EngagementName != "" && storedPlan.EngagementName != saved.EngagementName {
		return errors.New("saved scan engagement metadata does not match its scan record")
	}
	if storedPlan.EngagementID != "" && storedPlan.EngagementID != saved.EngagementID {
		return errors.New("saved scan engagement ID does not match its scan record")
	}
	// Older persisted plans predate engagement_name; recover it from the
	// canonical engagement record rather than substituting the profile ID.
	storedPlan.EngagementName = saved.EngagementName
	storedPlan.EngagementID = saved.EngagementID
	if storedPlan.ScopeReference == "" {
		storedPlan.ScopeReference = scopeReference(saved.ScopeYAML)
	}
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		return fmt.Errorf("load module registry: %w", err)
	}
	requestedPorts := append([]int(nil), storedPlan.Ports...)
	basePlan, err := scanner.BuildPlanWithPorts(saved.ProfileID, storedPlan.IncludeModules, storedPlan.ExcludeModules, saved.Preset, storedPlan.Targets, savedScope, registry, requestedPorts)
	if err != nil {
		return fmt.Errorf("revalidate saved scan plan: %w", err)
	}
	if err := bindAuthProfile(&basePlan, dependencies.AuthProfile); err != nil {
		return err
	}
	basePlan.EngagementName = saved.EngagementName
	basePlan.EngagementID = saved.EngagementID
	basePlan.ScopeReference = scopeReference(currentScopeYAML)
	basePlan.TaskTimeoutOverride = storedPlan.TaskTimeoutOverride
	applyProfileCoverageNotes(&basePlan)
	savedAuthorizationPlan := basePlan
	savedAuthorizationPlan.Tasks = cloneTasks(basePlan.Tasks)
	postConsent, _ := cmd.Flags().GetBool("allow-post")
	postRouteInputs, _ := cmd.Flags().GetStringArray("allow-post-route")
	postRouteApprovals, err := validatePOSTRouteApprovalsForInvocation(saved.ProfileID, postConsent, postRouteInputs)
	if err != nil {
		return err
	}
	savedAuthorizationPlan.PostConsentGranted = postConsent
	savedAuthorizationPlan.PostRouteApprovals = postRouteApprovals
	currentPlan, err := scanner.BuildPlanWithPortsAndConsent(saved.ProfileID, storedPlan.IncludeModules, storedPlan.ExcludeModules, saved.Preset, storedPlan.Targets, currentScope, registry, requestedPorts, postConsent)
	if err != nil {
		return fmt.Errorf("revalidate current authorization: %w", err)
	}
	applyProfileCoverageNotes(&currentPlan)
	resumedRestrictions := cloneScopeRestrictions(currentPlan.ScopeRestrictions)
	resumedRestrictions.PostConsent = postConsent
	basePlan.ResumeScope = &report.ScopeAuthorization{
		Grants: currentPlan.ScopeGrants, Exclusions: currentPlan.ScopeExclusions, Restrictions: resumedRestrictions,
	}
	basePlan.MaxRate = minPositive(basePlan.MaxRate, currentPlan.MaxRate, storedPlan.MaxRate)
	basePlan.MaxConcurrency = minPositive(basePlan.MaxConcurrency, currentPlan.MaxConcurrency, storedPlan.MaxConcurrency)
	basePlan.PostConsentGranted = postConsent
	basePlan.PostRouteApprovals = postRouteApprovals
	applyRequestedTimeout(&basePlan, timeout)
	storedByKey := make(map[string]scanner.Task, len(storedPlan.Tasks))
	for _, task := range storedPlan.Tasks {
		storedByKey[taskKey(task)] = task
	}
	for index := range savedAuthorizationPlan.Tasks {
		if previous, ok := storedByKey[taskKey(savedAuthorizationPlan.Tasks[index])]; ok {
			savedAuthorizationPlan.Tasks[index].Rate = minPositive(savedAuthorizationPlan.Tasks[index].Rate, previous.Rate)
			savedAuthorizationPlan.Tasks[index].Concurrency = minPositive(savedAuthorizationPlan.Tasks[index].Concurrency, previous.Concurrency)
			if previous.Timeout > 0 && (savedAuthorizationPlan.Tasks[index].Timeout <= 0 || previous.Timeout < savedAuthorizationPlan.Tasks[index].Timeout) {
				savedAuthorizationPlan.Tasks[index].Timeout = previous.Timeout
			}
		}
	}
	currentByKey := make(map[string]scanner.Task, len(currentPlan.Tasks))
	for _, task := range currentPlan.Tasks {
		currentByKey[taskKey(task)] = task
	}
	for i := range basePlan.Tasks {
		if previous, ok := storedByKey[taskKey(basePlan.Tasks[i])]; ok {
			if previous.ModuleID == "email-dns-audit" {
				selectors, selectorErr := email.ValidateDKIMSelectors(previous.DKIMSelectors)
				if selectorErr != nil {
					return fmt.Errorf("saved scan DKIM selector options are invalid: %w", selectorErr)
				}
				basePlan.Tasks[i].DKIMSelectors = selectors
			} else if len(previous.DKIMSelectors) > 0 {
				return errors.New("saved scan contains DKIM selector options on an unrelated module")
			}
			if previous.ModuleID == "dns-zone-transfer" {
				zone, zoneErr := dnsauditadapter.ValidateAXFRZone(previous.AXFRZone)
				if zoneErr != nil {
					return fmt.Errorf("saved scan AXFR options are invalid: %w", zoneErr)
				}
				basePlan.Tasks[i].AXFRZone = zone
			} else if previous.AXFRZone != "" {
				return errors.New("saved scan contains AXFR options on an unrelated module")
			}
			basePlan.Tasks[i].Rate = minPositive(basePlan.Tasks[i].Rate, previous.Rate)
			basePlan.Tasks[i].Concurrency = minPositive(basePlan.Tasks[i].Concurrency, previous.Concurrency)
			if previous.Timeout > 0 && (basePlan.Tasks[i].Timeout <= 0 || previous.Timeout < basePlan.Tasks[i].Timeout) {
				basePlan.Tasks[i].Timeout = previous.Timeout
				syncTaskCheckBudgets(&basePlan.Tasks[i])
			}
		}
		if current, ok := currentByKey[taskKey(basePlan.Tasks[i])]; ok {
			basePlan.Tasks[i].InitialStatus = current.InitialStatus
			basePlan.Tasks[i].InitialReason = current.InitialReason
			basePlan.Tasks[i].PostConsent = current.PostConsent
			if current.InitialStatus != report.ExecutionDeniedScope {
				basePlan.Tasks[i].AuthorizedScope = currentScope
			}
			basePlan.Tasks[i].Rate = minPositive(basePlan.Tasks[i].Rate, current.Rate)
			basePlan.Tasks[i].Concurrency = minPositive(basePlan.Tasks[i].Concurrency, current.Concurrency)
		} else {
			basePlan.Tasks[i].InitialStatus = report.ExecutionDeniedScope
			basePlan.Tasks[i].InitialReason = "task is no longer included in the current authorization scope"
		}
		if task := &basePlan.Tasks[i]; task.ModuleID == "dns-zone-transfer" && task.AXFRZone != "" {
			if err := currentScope.Authorize(scope.Request{Host: task.AXFRZone, Port: 53, Action: scope.ActionActive, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
				task.InitialStatus = report.ExecutionDeniedScope
				task.InitialReason = "AXFR zone is outside the current authorization scope"
			}
		}
	}
	applyRequestedLimits(&basePlan, threads, rate)
	basePlan = scopeTaskIDs(basePlan, scanID)
	basePlan, err = preserveStoredTaskIDs(basePlan, storedPlan)
	if err != nil {
		return fmt.Errorf("reconcile saved scan task identifiers: %w", err)
	}
	applyRequestedTimeout(&savedAuthorizationPlan, timeout)
	applyRequestedLimits(&savedAuthorizationPlan, threads, rate)
	savedAuthorizationPlan = scopeTaskIDs(savedAuthorizationPlan, scanID)
	savedAuthorizationPlan, err = preserveStoredTaskIDs(savedAuthorizationPlan, storedPlan)
	if err != nil {
		return fmt.Errorf("reconcile saved authorization task identifiers: %w", err)
	}
	storedTasks, err := store.GetScanTasks(cmd.Context(), scanID)
	if err != nil {
		return err
	}
	adaptiveTasks, adaptiveWarnings, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, storedPlan, storedTasks, currentScope)
	if err != nil {
		return fmt.Errorf("restore adaptive web work: %w", err)
	}
	basePlan.Tasks = append(basePlan.Tasks, adaptiveTasks...)
	basePlan.Warnings = appendUniqueStrings(basePlan.Warnings, adaptiveWarnings...)
	if len(adaptiveTasks) > 0 {
		if basePlan.ModuleVersions == nil {
			basePlan.ModuleVersions = make(map[string]string)
		}
		for _, task := range adaptiveTasks {
			basePlan.ModuleVersions[task.ModuleID] = task.ModuleVersion
		}
	}
	fullPlan := basePlan
	fullPlan.Tasks = cloneTasks(basePlan.Tasks)
	savedReport, savedReportErr := store.GetScanReport(cmd.Context(), scanID)
	if savedReportErr != nil && !errors.Is(savedReportErr, sql.ErrNoRows) {
		return fmt.Errorf("load saved scan checkpoint report: %w", savedReportErr)
	}
	var savedReportForCompatibility *report.Report
	if savedReportErr == nil {
		savedReportForCompatibility = &savedReport
	}
	priorAttempts, err := store.ListScanAttempts(cmd.Context(), scanID)
	if err != nil {
		return fmt.Errorf("load saved scan attempt metadata: %w", err)
	}
	priorSchemaVersion := priorAttempts[len(priorAttempts)-1].SchemaVersion
	checkpointCompatible := checkpointConfigurationCompatible(storedPlan, fullPlan, savedReportForCompatibility) && checkpointSchemaCompatible(priorSchemaVersion, savedReportForCompatibility)
	if !checkpointCompatible {
		const warning = "Saved task observations were not reused because the effective configuration, authorization scope, or report schema changed."
		fullPlan.Warnings = append(append([]string(nil), fullPlan.Warnings...), warning)
		basePlan.Warnings = append(append([]string(nil), basePlan.Warnings...), warning)
	}
	expectedTaskIDs := make(map[string]scanner.Task, len(basePlan.Tasks))
	for _, task := range basePlan.Tasks {
		expectedTaskIDs[task.ID] = task
	}
	results := make(map[string]scanner.TaskResult, len(storedTasks))
	storedStatus := make(map[string]string, len(storedTasks))
	resultAvailable := make(map[string]bool, len(storedTasks))
	recordedPOSTAttempts := make(map[string]bool)
	for _, task := range storedTasks {
		expected, ok := expectedTaskIDs[task.ID]
		if !ok || expected.ModuleID != task.ModuleID {
			return fmt.Errorf("saved task %q is not part of the validated scan plan", task.ID)
		}
		taskResult, available, err := decodeStoredTaskResult(task, expected)
		if err != nil {
			return fmt.Errorf("saved task %q result is invalid: %w", task.ID, err)
		}
		if available {
			resultAvailable[task.ID] = true
		}
		if available && hasRecordedPOSTMarkerAttempt(expected, taskResult) {
			// A request that reached client.Do may have persisted the marker. Keep
			// its evidence and never replay the candidate automatically.
			recordedPOSTAttempts[task.ID] = true
			results[task.ID] = taskResult
		} else if available && mayReuseTaskCheckpoint(checkpointCompatible, expected.InitialStatus != report.ExecutionDeniedScope) {
			results[task.ID] = taskResult
		}
		storedStatus[task.ID] = task.Status
	}
	if len(results) > 0 {
		checkpointReport := buildScanReport(scanID, saved.ProfileID, fullPlan, results, dependencies.AppVersion)
		if err := checkpointReport.Validate(); err != nil {
			return fmt.Errorf("saved scan checkpoint violates report integrity: %w", err)
		}
	}
	completeIDs := make(map[string]bool)
	terminalIDs := make(map[string]bool)
	for taskID, status := range storedStatus {
		currentTask := expectedTaskIDs[taskID]
		stillDenied := currentTask.InitialStatus == report.ExecutionDeniedScope
		completeIDs[taskID] = checkpointCompatible && !stillDenied && status == string(report.ExecutionCompleted) && resultAvailable[taskID]
		terminalIDs[taskID] = completeIDs[taskID] || recordedPOSTAttempts[taskID] || stillDenied && status == string(report.ExecutionDeniedScope) && resultAvailable[taskID]
	}
	filtered := basePlan.Tasks[:0]
	for _, task := range basePlan.Tasks {
		if terminalIDs[task.ID] {
			continue
		}
		if task.InitialStatus == report.ExecutionDeniedScope {
			filtered = append(filtered, task)
			continue
		}
		filtered = append(filtered, task)
	}
	for i := range filtered {
		dependenciesForTask := filtered[i].Dependencies[:0]
		for _, dependencyID := range filtered[i].Dependencies {
			if !completeIDs[dependencyID] {
				dependenciesForTask = append(dependenciesForTask, dependencyID)
			}
		}
		filtered[i].Dependencies = dependenciesForTask
	}
	basePlan.Tasks = filtered
	var adapters map[string]scanner.Adapter
	if requiresAdapters(basePlan) {
		adapters, err = buildScanAdapters(dependencies, root)
		if err != nil {
			return fmt.Errorf("resume %s preflight: initialize Tool Manager adapters: %w", scanID, err)
		}
		if err := validatePlanAdapters(basePlan, adapters); err != nil {
			return fmt.Errorf("resume %s preflight: %w", scanID, err)
		}
	}
	attemptNumber, err := store.BeginScanAttempt(cmd.Context(), scanID, fullPlan.ScopeReference, scanConfigurationDigest(fullPlan), report.ReportSchemaVersion)
	if err != nil {
		return fmt.Errorf("begin resume attempt for scan %s: %w", scanID, err)
	}
	basePlan.ExecutionAttempt = attemptNumber
	fullPlan.ExecutionAttempt = attemptNumber
	planJSON, err := json.Marshal(fullPlan)
	if err != nil {
		return failStartedResume(store, scanID, err)
	}
	if err := store.UpdateScanPlan(cmd.Context(), scanID, planJSON); err != nil {
		return failStartedResume(store, scanID, fmt.Errorf("save resumed scan plan: %w", err))
	}
	finalizationBudget := newScanFinalizationBudget(cmd.Context())
	defer finalizationBudget.Close()
	runCtx, cancelRun := scanRunContext(cmd.Context(), runBudget)
	defer cancelRun()
	checkpointPersistence, persistErr := scheduleAndPersist(runCtx, finalizationBudget, store, scanID, saved.EngagementID, attemptNumber, basePlan, adapters, scanner.SchedulerLimits{Concurrency: threads, Rate: rate}, results, dependencies.AppVersion)
	fullPlan, adaptivePersistence, adaptiveErr := runAdaptiveWebStages(runCtx, finalizationBudget, store, scanID, saved.EngagementID, attemptNumber, fullPlan, adapters, scanner.SchedulerLimits{Concurrency: threads, Rate: rate}, results, dependencies.AppVersion)
	checkpointPersistence += adaptivePersistence
	persistErr = errors.Join(persistErr, adaptiveErr)
	finalizationStarted := time.Now()
	status := scanStatus(runCtx, results)
	incompleteTasks := incompleteTaskCount(fullPlan, results)
	resumableTasks := resumeEligibleTaskCount(fullPlan, results)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		status = statusAfterRunBudgetExpiry(fullPlan, results)
	}
	if status == "completed" && len(basePlan.Tasks) == 0 {
		status = "completed"
	}
	finalReport := buildScanReport(scanID, saved.ProfileID, fullPlan, results, dependencies.AppVersion)
	var continuationEstimate *scanner.PlanWorkEstimate
	if status == "paused" {
		estimate := estimateResumeWork(fullPlan, results)
		recordDeadlineContinuation(&finalReport, context.Cause(runCtx), runBudget, estimate)
		continuationEstimate = &estimate
	}
	summary := scanSummary{Status: status, TaskCount: len(fullPlan.Tasks), ResultCount: len(results), IncompleteTaskCount: incompleteTasks, ResumeEligibleTaskCount: resumableTasks, RunBudgetMS: durationMilliseconds(runBudget), ContinuationEstimate: continuationEstimate}
	persistErr = errors.Join(persistErr, finalizeScanReport(finalizationBudget, store, scanID, saved.EngagementID, status, summary, checkpointPersistence, finalizationStarted, finalReport))
	if persistErr != nil {
		return fmt.Errorf("resume %s: persist progress: %w", scanID, persistErr)
	}
	return writeScanResultWithResumeNotice(cmd, finalReport, outputPath, jsonOutput, status, resumableTasks, continuationEstimate)
}

func failStartedResume(store *storage.Store, scanID string, cause error) error {
	finalizeCtx, cancel := context.WithTimeout(context.Background(), localFinalizationTimeout)
	defer cancel()
	summary, _ := json.Marshal(scanSummary{Status: "failed"})
	statusErr := store.UpdateScanStatus(finalizeCtx, scanID, "failed", time.Now().UTC(), summary)
	if statusErr != nil {
		return errors.Join(cause, fmt.Errorf("mark failed resume attempt: %w", statusErr))
	}
	return cause
}

type scanSummary struct {
	Status                  string                    `json:"status"`
	TaskCount               int                       `json:"task_count"`
	ResultCount             int                       `json:"result_count"`
	IncompleteTaskCount     int                       `json:"incomplete_task_count,omitempty"`
	ResumeEligibleTaskCount int                       `json:"resume_eligible_task_count,omitempty"`
	RunBudgetMS             int64                     `json:"run_budget_ms,omitempty"`
	ContinuationEstimate    *scanner.PlanWorkEstimate `json:"continuation_estimate,omitempty"`
	PersistenceDurationNS   *int64                    `json:"persistence_duration_ns,omitempty"`
	FinalizationDurationNS  *int64                    `json:"finalization_duration_ns,omitempty"`
}

func openScanStore(dependencies scanDependencies, root string) (*storage.Store, error) {
	directory := filepath.Join(root, ".local", "share", "penta")
	if err := verifyExistingPathWithin(root, directory); err != nil {
		return nil, fmt.Errorf("scan database must stay inside the workspace: %w", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create scan database directory: %w", err)
	}
	resolvedDirectory, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, fmt.Errorf("resolve scan database directory: %w", err)
	}
	if !pathWithin(root, resolvedDirectory) {
		return nil, errors.New("scan database must stay inside the workspace")
	}
	path := filepath.Join(resolvedDirectory, "penta.db")
	if dependencies.OpenStore != nil {
		store, err := dependencies.OpenStore(path)
		if err != nil {
			return nil, fmt.Errorf("open scan database: %w", err)
		}
		return store, nil
	}
	store, err := storage.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open scan database: %w", err)
	}
	return store, nil
}

func buildScanAdapters(dependencies scanDependencies, root string) (map[string]scanner.Adapter, error) {
	if dependencies.Adapters != nil {
		adapters, err := dependencies.Adapters(root)
		if err != nil {
			return nil, err
		}
		return registerAuthenticatedWebAdapter(adapters, dependencies), nil
	}
	manager, err := defaultToolManagerFactory("")
	if err != nil {
		return nil, err
	}
	runner := &scanner.ProcessRunner{Tools: manager, Workspace: root}
	localCollector := audit.LinuxCollector{Commands: localadapter.ManagedCommandRunner{Runner: runner}}
	adapters := map[string]scanner.Adapter{
		"dns-inventory":               dns.DNSXAdapter{Runner: runner},
		"dnssec-audit":                dnsauditadapter.DNSSECAdapter{},
		"dns-zone-transfer":           dnsauditadapter.AXFRAdapter{},
		"linux-inventory":             localadapter.Adapter{Collector: localCollector, ToolStatus: manager},
		"container-inventory":         localadapter.Adapter{Collector: localCollector, ToolStatus: manager},
		"kubernetes-inventory":        localadapter.Adapter{Collector: localCollector, ToolStatus: manager},
		"network-inventory":           localadapter.Adapter{Collector: localCollector, ToolStatus: manager},
		"proxy-inventory":             localadapter.Adapter{Collector: localCollector, ToolStatus: manager},
		"vpn-inventory":               localadapter.Adapter{Collector: localCollector, ToolStatus: manager},
		"core-inventory":              localadapter.Adapter{Collector: localCollector, ToolStatus: manager},
		"email-dns-audit":             email.DNSAdapter{},
		"mail-starttls-audit":         email.MailTLSAdapter{},
		"passive-subdomain-discovery": dns.SubfinderAdapter{Runner: runner},
		"tls-audit":                   tlsadapter.Adapter{},
		"http-analysis":               httpadapter.Adapter{Runner: runner},
		"web-route-discovery":         webdiscoveryadapter.Adapter{AuthProfile: dependencies.AuthProfile, CredentialLookup: credentialLookup(dependencies)},
		"web-parameter-validation":    webvalidationadapter.Adapter{},
		"panel-fingerprint":           proxyvpnadapter.PanelAdapter{},
		"web-template-audit":          nuclei.Adapter{Runner: runner, Workspace: root, TemplateRoot: filepath.Join(root, "templates", "nuclei-safe")},
		"network-service-audit":       nmap.Adapter{Runner: runner},
		"postgres-capability": postgresadapter.CapabilityAdapter{
			Probe: postgresadapter.ProtocolProbe{Probe: audit.PostgresProbe{
				TLSMetadata: true, CheckTLSVersions: true, CheckCipherSuites: true, CheckGSSENC: true,
			}},
			StartupUser: dependencies.PostgresStartupUser, StartupDatabase: dependencies.PostgresStartupDatabase,
		},
		"postgres-inventory":   postgresadapter.InventoryAdapter{Credentials: dependencies.PostgresCredentials},
		"mysql-capability":     mysqladapter.Adapter{},
		"mongodb-capability":   mongodbadapter.Adapter{},
		"search-api-audit":     serviceapiadapter.Adapter{},
		"docker-api-audit":     serviceapiadapter.Adapter{},
		"kubernetes-api-audit": serviceapiadapter.Adapter{},
	}
	return registerAuthenticatedWebAdapter(adapters, dependencies), nil
}

func credentialLookup(dependencies scanDependencies) func(string) (string, bool) {
	if dependencies.CredentialLookup != nil {
		return dependencies.CredentialLookup
	}
	return os.LookupEnv
}

func registerAuthenticatedWebAdapter(adapters map[string]scanner.Adapter, dependencies scanDependencies) map[string]scanner.Adapter {
	if adapters == nil {
		adapters = make(map[string]scanner.Adapter)
	}
	adapter := webdiscoveryadapter.Adapter{AuthProfile: dependencies.AuthProfile, CredentialLookup: credentialLookup(dependencies)}
	switch routeAdapter := adapters["web-route-discovery"].(type) {
	case webdiscoveryadapter.Adapter:
		adapter.Resolver = routeAdapter.Resolver
		adapter.MaxPages = routeAdapter.MaxPages
		adapter.MaxDepth = routeAdapter.MaxDepth
		adapter.MaxResponseBytes = routeAdapter.MaxResponseBytes
		adapter.ResponseHeaderWait = routeAdapter.ResponseHeaderWait
	case *webdiscoveryadapter.Adapter:
		if routeAdapter != nil {
			adapter.Resolver = routeAdapter.Resolver
			adapter.MaxPages = routeAdapter.MaxPages
			adapter.MaxDepth = routeAdapter.MaxDepth
			adapter.MaxResponseBytes = routeAdapter.MaxResponseBytes
			adapter.ResponseHeaderWait = routeAdapter.ResponseHeaderWait
		}
	}
	if adapters["authenticated-web-observation"] == nil {
		adapters["authenticated-web-observation"] = adapter
	}
	if adapters["authenticated-object-access"] == nil {
		adapters["authenticated-object-access"] = adapters["authenticated-web-observation"]
	}
	if adapters["authenticated-function-access"] == nil {
		adapters["authenticated-function-access"] = adapters["authenticated-web-observation"]
	}
	return adapters
}

func buildAdaptiveWebRouteTasks(plan scanner.Plan, results map[string]scanner.TaskResult) []scanner.Task {
	const routeDiscoveryTimeout = 5 * time.Minute
	if plan.ProfileID != "blackbox-full" {
		return nil
	}
	tasks := make([]scanner.Task, 0)
	for _, source := range plan.Tasks {
		if source.ModuleID != "http-analysis" || source.Action != scope.ActionActive || source.Category != "http" || source.Method != "HEAD" || !source.Target.Networkable() {
			continue
		}
		result, ok := results[source.ID]
		if !ok || result.TaskID != source.ID || result.ModuleID != source.ModuleID || (result.Status != report.ExecutionCompleted && result.Status != report.ExecutionPartial) {
			continue
		}
		detected := false
		for _, asset := range result.Assets {
			if asset.Type != "web_service" {
				continue
			}
			host, rawPort, err := net.SplitHostPort(strings.TrimSpace(asset.Address))
			if err != nil || !strings.EqualFold(strings.Trim(host, "[]"), source.Target.Host) {
				continue
			}
			port, err := strconv.Atoi(rawPort)
			if err != nil || port != source.Port {
				continue
			}
			status, ok := asset.Metadata["status_code"].(int)
			if !ok {
				if raw, rawOK := asset.Metadata["status_code"].(float64); rawOK {
					status, ok = int(raw), true
				}
			}
			if !ok || status < 100 || status > 599 {
				continue
			}
			detected = true
			break
		}
		if !detected {
			continue
		}

		timeout := routeDiscoveryTimeout
		if plan.TaskTimeoutOverride > 0 && plan.TaskTimeoutOverride < timeout {
			timeout = plan.TaskTimeoutOverride
		}
		task := scanner.Task{
			ID:       adaptiveTaskID("web-route-discovery", source.ID, source.Target.Host, strconv.Itoa(source.Port)),
			ModuleID: "web-route-discovery", ModuleVersion: "0.1.0", ProfileID: plan.ProfileID,
			Target: source.Target, Port: source.Port, Action: scope.ActionActive, Method: "GET", Category: "http",
			Rate: source.Rate, Concurrency: source.Concurrency, HostsRequested: source.HostsRequested,
			MaxDiscoveredHosts: source.MaxDiscoveredHosts, MaxResolvedAddresses: source.MaxResolvedAddresses,
			Preset: source.Preset, Timeout: timeout, AuthorizedScope: source.AuthorizedScope,
		}
		if err := task.AuthorizedScope.Authorize(scope.Request{Host: task.Target.Host, Port: task.Port, Action: task.Action, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
			task.InitialStatus = report.ExecutionDeniedScope
			task.InitialReason = "discovered web origin is not authorized for GET route discovery"
		}
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks
}

func adaptiveTaskID(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return parts[0] + "-" + hex.EncodeToString(digest[:12])
}

func applyDNSOptions(plan *scanner.Plan, selectors []string, rawAXFRZone string) error {
	if plan == nil {
		return errors.New("DNS options require a scan plan")
	}
	selectors, err := email.ValidateDKIMSelectors(selectors)
	if err != nil {
		return fmt.Errorf("DKIM selector options: %w", err)
	}
	zone := ""
	if strings.TrimSpace(rawAXFRZone) != "" {
		zone, err = dnsauditadapter.ValidateAXFRZone(rawAXFRZone)
		if err != nil {
			return fmt.Errorf("AXFR zone option: %w", err)
		}
	}
	var hasEmail, hasAXFR bool
	for _, task := range plan.Tasks {
		hasEmail = hasEmail || task.ModuleID == "email-dns-audit"
		hasAXFR = hasAXFR || task.ModuleID == "dns-zone-transfer"
	}
	if len(selectors) > 0 && !hasEmail {
		return errors.New("--dkim-selector requires the email-dns-audit module")
	}
	if hasAXFR && zone == "" {
		return errors.New("dns-zone-transfer requires exactly one --axfr-zone value")
	}
	if !hasAXFR && zone != "" {
		return errors.New("--axfr-zone requires the explicitly selected dns-zone-transfer module")
	}
	for index := range plan.Tasks {
		task := &plan.Tasks[index]
		switch task.ModuleID {
		case "email-dns-audit":
			task.DKIMSelectors = append([]string(nil), selectors...)
		case "dns-zone-transfer":
			task.AXFRZone = zone
			if err := task.AuthorizedScope.Authorize(scope.Request{Host: zone, Port: 53, Action: scope.ActionActive, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
				task.InitialStatus = report.ExecutionDeniedScope
				task.InitialReason = "AXFR zone is outside the authorized scope"
			}
		}
	}
	return nil
}

func configurePostgresRuntime(dependencies scanDependencies, user, database, passwordEnv string, loadPassword bool, lookup func(string) string) (scanDependencies, error) {
	if !validEnvironmentName(passwordEnv) {
		return scanDependencies{}, errors.New("--pg-password-env must name a valid environment variable")
	}
	dependencies.PostgresStartupUser = user
	dependencies.PostgresStartupDatabase = database
	dependencies.PostgresCredentials = nil
	if loadPassword && user != "" && database != "" {
		if lookup == nil {
			lookup = os.Getenv
		}
		if password := lookup(passwordEnv); password != "" {
			dependencies.PostgresCredentials = &audit.PostgresCredentials{User: user, Database: database, Password: password}
		}
	}
	return dependencies, nil
}

func requiresAdapters(plan scanner.Plan) bool {
	for _, task := range plan.Tasks {
		if task.InitialStatus == "" {
			return true
		}
	}
	return false
}

func validatePlanAdapters(plan scanner.Plan, adapters map[string]scanner.Adapter) error {
	for _, task := range plan.Tasks {
		if task.InitialStatus != "" {
			continue
		}
		if adapters[task.ModuleID] == nil {
			return fmt.Errorf("module %q has no registered planner adapter", task.ModuleID)
		}
	}
	return nil
}

const maxProgressReportSnapshots = 32
const localFinalizationTimeout = 10 * time.Second

type scanPersistenceStore interface {
	UpsertTaskForAttempt(context.Context, string, int, storage.TaskRecord, storage.TaskRecord) error
	PersistScanReport(context.Context, string, string, report.Report) error
	UpdateScanPlan(context.Context, string, []byte) error
	UpdateScanStatus(context.Context, string, string, time.Time, []byte) error
}

type scanFinalizationBudget struct {
	parent context.Context
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
}

func newScanFinalizationBudget(parent context.Context) *scanFinalizationBudget {
	if parent == nil {
		parent = context.Background()
	}
	return &scanFinalizationBudget{parent: parent}
}

func (budget *scanFinalizationBudget) Context() (context.Context, context.CancelFunc) {
	if budget.parent.Err() == nil {
		return context.WithTimeout(budget.parent, localFinalizationTimeout)
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.ctx == nil {
		budget.ctx, budget.cancel = context.WithTimeout(context.WithoutCancel(budget.parent), localFinalizationTimeout)
	}
	return budget.ctx, func() {}
}

func (budget *scanFinalizationBudget) Close() {
	budget.mu.Lock()
	cancel := budget.cancel
	budget.cancel = nil
	budget.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func finalizeScanReport(budget *scanFinalizationBudget, store scanPersistenceStore, scanID, engagementID, status string, summary scanSummary, checkpointPersistence time.Duration, finalizationStarted time.Time, finalReport report.Report) error {
	finalizeCtx, cancel := budget.Context()
	defer cancel()
	if finalizationStarted.IsZero() {
		finalizationStarted = time.Now()
	}
	persistenceStarted := time.Now()
	reportErr := store.PersistScanReport(finalizeCtx, scanID, engagementID, finalReport)
	checkpointPersistence += time.Since(persistenceStarted)
	summary.PersistenceDurationNS = durationNanoseconds(checkpointPersistence)
	summary.FinalizationDurationNS = durationNanoseconds(time.Since(finalizationStarted))
	encodedSummary, summaryErr := json.Marshal(summary)
	statusErr := store.UpdateScanStatus(finalizeCtx, scanID, status, time.Now().UTC(), encodedSummary)
	return errors.Join(
		persistenceFailure("could not persist the final scan report", reportErr),
		persistenceFailure("could not encode the final scan summary", summaryErr),
		persistenceFailure("could not finalize the scan status", statusErr),
	)
}

func durationNanoseconds(duration time.Duration) *int64 {
	if duration < 0 {
		return nil
	}
	value := int64(duration)
	return &value
}

func persistenceFailure(message string, cause error) error {
	if cause == nil {
		return nil
	}
	return report.NewExecutionFailure(report.ErrorPersistenceFailed, "storage", message, false, cause)
}

func shouldPersistProgressReport(completed, total int) bool {
	if total < 1 || completed < 1 {
		return false
	}
	if completed >= total || completed == 1 {
		return true
	}
	interval := (total + (maxProgressReportSnapshots - 3)) / (maxProgressReportSnapshots - 2)
	if interval < 1 {
		interval = 1
	}
	return completed%interval == 0
}

func scheduleAndPersist(ctx context.Context, budget *scanFinalizationBudget, store scanPersistenceStore, scanID, engagementID string, attemptNumber int, plan scanner.Plan, adapters map[string]scanner.Adapter, limits scanner.SchedulerLimits, results map[string]scanner.TaskResult, appVersion string) (time.Duration, error) {
	return scheduleAndPersistStage(ctx, budget, store, scanID, engagementID, attemptNumber, plan, plan, adapters, limits, results, appVersion)
}

func scheduleAndPersistStage(ctx context.Context, budget *scanFinalizationBudget, store scanPersistenceStore, scanID, engagementID string, attemptNumber int, executionPlan, reportPlan scanner.Plan, adapters map[string]scanner.Adapter, limits scanner.SchedulerLimits, results map[string]scanner.TaskResult, appVersion string) (time.Duration, error) {
	var mu sync.Mutex
	var firstErr error
	var persistenceDuration time.Duration
	completed := 0
	plannedTasks := make(map[string]scanner.Task, len(executionPlan.Tasks))
	for _, task := range executionPlan.Tasks {
		plannedTasks[task.ID] = task
	}
	limits.POSTAttemptRecorder = func(_ context.Context, attempt requestgate.POSTMarkerAttempt) error {
		mu.Lock()
		defer mu.Unlock()
		task, exists := plannedTasks[attempt.TaskID]
		if !exists || !taskMatchesPOSTMarkerAttempt(task, attempt) {
			return errors.New("POST marker attempt does not match a planned candidate")
		}
		now := time.Now().UTC()
		evidence := postMarkerAttemptEvidence(task, attempt, now)
		attemptResult := scanner.TaskResult{
			TaskID: task.ID, ModuleID: task.ModuleID, Target: task.Target.Host, Port: task.Port,
			Status:    report.ExecutionPartial,
			Reason:    "POST marker attempt was durably started; target outcome is unknown until the adapter records a result.",
			StartedAt: now, Evidence: []report.Evidence{evidence},
		}
		currentResult := attemptResult
		if previous, exists := results[task.ID]; exists {
			currentResult = mergeTaskResults(previous, attemptResult)
		}
		encoded, err := json.Marshal(currentResult)
		if err != nil {
			return errors.New("could not encode durable POST marker attempt checkpoint")
		}
		attemptEncoded, err := json.Marshal(attemptResult)
		if err != nil {
			return errors.New("could not encode durable POST marker attempt history")
		}
		safeContext, cancelFinalization := budget.Context()
		defer cancelFinalization()
		currentTask := storage.TaskRecord{
			ID: task.ID, ModuleID: task.ModuleID, Status: string(report.ExecutionPartial), Target: task.Target.Host, Port: task.Port,
			Reason: currentResult.Reason, ResultJSON: encoded, StartedAt: now,
		}
		attemptTask := currentTask
		attemptTask.ResultJSON = attemptEncoded
		persistenceStarted := time.Now()
		err = store.UpsertTaskForAttempt(safeContext, scanID, attemptNumber, currentTask, attemptTask)
		persistenceDuration += time.Since(persistenceStarted)
		if err != nil {
			failure := persistenceFailure("could not durably record the POST marker attempt before sending", err)
			if firstErr == nil {
				firstErr = failure
			}
			return failure
		}
		results[task.ID] = currentResult
		return nil
	}
	progress := func(taskResult scanner.TaskResult) {
		mu.Lock()
		defer mu.Unlock()
		completed++
		attemptResult := taskResult
		if previous, exists := results[taskResult.TaskID]; exists {
			taskResult = mergeTaskResults(previous, taskResult)
		}
		results[taskResult.TaskID] = taskResult
		safeContext, cancelFinalization := budget.Context()
		defer cancelFinalization()
		encoded, err := json.Marshal(taskResult)
		attemptEncoded, attemptErr := json.Marshal(attemptResult)
		if err == nil {
			err = attemptErr
		}
		if err == nil {
			currentTask := storage.TaskRecord{
				ID: taskResult.TaskID, ModuleID: taskResult.ModuleID, Status: string(taskResult.Status),
				Target: taskResult.Target, Port: taskResult.Port, Reason: taskResult.Reason,
				ResultJSON: encoded, StartedAt: taskResult.StartedAt, CompletedAt: taskResult.CompletedAt,
			}
			attemptTask := currentTask
			attemptTask.Status, attemptTask.Reason = string(attemptResult.Status), attemptResult.Reason
			attemptTask.ResultJSON = attemptEncoded
			attemptTask.StartedAt, attemptTask.CompletedAt = attemptResult.StartedAt, attemptResult.CompletedAt
			persistenceStarted := time.Now()
			err = store.UpsertTaskForAttempt(safeContext, scanID, attemptNumber, currentTask, attemptTask)
			persistenceDuration += time.Since(persistenceStarted)
		}
		if err == nil && shouldPersistProgressReport(completed, len(executionPlan.Tasks)) {
			currentReport := buildScanReport(scanID, reportPlan.ProfileID, reportPlan, results, appVersion)
			persistenceStarted := time.Now()
			err = store.PersistScanReport(safeContext, scanID, engagementID, currentReport)
			persistenceDuration += time.Since(persistenceStarted)
		}
		if err == nil {
			var summary []byte
			summary, err = json.Marshal(scanSummary{Status: "running", TaskCount: len(reportPlan.Tasks), ResultCount: len(results), PersistenceDurationNS: durationNanoseconds(persistenceDuration)})
			if err == nil {
				persistenceStarted := time.Now()
				err = store.UpdateScanStatus(safeContext, scanID, "running", time.Time{}, summary)
				persistenceDuration += time.Since(persistenceStarted)
			}
		}
		if err != nil && firstErr == nil {
			firstErr = persistenceFailure("could not persist the scan checkpoint", err)
		}
	}
	_ = (scanner.Scheduler{}).Run(ctx, executionPlan, adapters, limits, progress)
	return persistenceDuration, firstErr
}

func taskMatchesPOSTMarkerAttempt(task scanner.Task, attempt requestgate.POSTMarkerAttempt) bool {
	if task.ModuleID != "web-parameter-validation" || !strings.EqualFold(strings.TrimSpace(attempt.Method), "POST") ||
		strings.TrimSpace(attempt.TaskID) != task.ID || strings.TrimSpace(attempt.MarkerID) == "" || len(attempt.MarkerID) > 128 {
		return false
	}
	attemptURL, err := url.Parse(strings.TrimSpace(attempt.URL))
	if err != nil || attemptURL == nil || attemptURL.User != nil || attemptURL.Fragment != "" || attemptURL.RawQuery != "" || attemptURL.Opaque != "" {
		return false
	}
	for _, candidate := range task.WebProbeTargets {
		if !strings.EqualFold(strings.TrimSpace(candidate.Method), "POST") || !candidate.MarkerAllowed || !candidate.CheckXSS || candidate.Parameter != attempt.Parameter {
			continue
		}
		candidateURL, parseErr := url.Parse(candidate.URL)
		if parseErr != nil || candidateURL == nil || candidateURL.User != nil || candidateURL.Fragment != "" || candidateURL.RawQuery != "" {
			continue
		}
		if strings.EqualFold(candidateURL.Scheme, attemptURL.Scheme) && strings.EqualFold(candidateURL.Host, attemptURL.Host) && candidateURL.Path == attemptURL.Path {
			return true
		}
	}
	return false
}

func postMarkerAttemptEvidence(task scanner.Task, attempt requestgate.POSTMarkerAttempt, observedAt time.Time) report.Evidence {
	endpoint, _ := url.Parse(attempt.URL)
	path := "/"
	if endpoint != nil && endpoint.Path != "" {
		path = safePOSTMarkerPath(endpoint.Path)
	}
	content, _ := json.Marshal(map[string]any{
		"method": "POST", "path": path, "path_fingerprint": shortHash(endpointPath(attempt.URL)),
		"parameter": attempt.Parameter, "marker_id": attempt.MarkerID,
		"response_status": "unavailable", "persistence": "submission_outcome_unknown",
		"verification_path": "", "cleanup": "not_attempted_no_safe_cleanup_operation", "marker_may_remain": true,
		"request_attempted": "in_flight", "response_body_saved": false, "executable_payload_sent": false,
	})
	return report.Evidence{
		ID:   stableReportID("web-post-marker-evidence", task.ID, path, attempt.Parameter),
		Kind: "web_post_marker_attempt", SourceTool: "PENTAGRA built-in plain POST marker",
		SubjectID: stableReportID("web-post-marker-route", task.Target.Host, path), CollectedAt: observedAt.UTC(), Content: string(content),
	}
}

func endpointPath(rawURL string) string {
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint == nil || endpoint.Path == "" {
		return "/"
	}
	return endpoint.Path
}

func safePOSTMarkerPath(path string) string {
	if path == "" {
		return "/"
	}
	if strings.ContainsAny(path, "\r\n") {
		return "/[invalid-path]"
	}
	if len(path) > 512 {
		return "/[redacted-route]"
	}
	parts := strings.Split(path, "/")
	for index, part := range parts {
		if index > 0 && sensitivePOSTPathKey(parts[index-1]) {
			parts[index] = "{redacted}"
			continue
		}
		if len(part) >= 32 {
			parts[index] = "{redacted}"
		}
	}
	return security.Redact(strings.Join(parts, "/"))
}

func sensitivePOSTPathKey(segment string) bool {
	for _, token := range strings.FieldsFunc(strings.ToLower(segment), func(character rune) bool {
		return character == '-' || character == '_' || character == '.'
	}) {
		switch token {
		case "auth", "authorization", "password", "passwd", "secret", "token", "apikey", "key", "session", "sid", "signature":
			return true
		}
	}
	return false
}

func taskHasPOSTMarker(task scanner.Task) bool {
	for _, candidate := range task.WebProbeTargets {
		if strings.EqualFold(strings.TrimSpace(candidate.Method), "POST") && candidate.MarkerAllowed && candidate.CheckXSS {
			return true
		}
	}
	return false
}

func storedPOSTMarkerRoutes(tasks []scanner.Task) []string {
	routes := make([]string, 0)
	for _, task := range tasks {
		if path := postMarkerTaskPath(task); path != "" {
			routes = append(routes, path)
		}
	}
	return routes
}

func postMarkerTaskPath(task scanner.Task) string {
	if !taskHasPOSTMarker(task) {
		return ""
	}
	for _, candidate := range task.WebProbeTargets {
		if !strings.EqualFold(strings.TrimSpace(candidate.Method), "POST") || !candidate.MarkerAllowed || !candidate.CheckXSS {
			continue
		}
		endpoint, err := url.Parse(candidate.URL)
		if err != nil || endpoint == nil || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return ""
		}
		paths, err := scanner.NormalizePOSTRouteApprovals([]string{endpoint.Path})
		if err != nil || len(paths) != 1 {
			return ""
		}
		return paths[0]
	}
	return ""
}

func postRouteApproved(approvedRoutes []string, path string) bool {
	if path == "" {
		return false
	}
	for _, approved := range approvedRoutes {
		if approved == path {
			return true
		}
	}
	return false
}

func hasRecordedPOSTMarkerAttempt(task scanner.Task, result scanner.TaskResult) bool {
	if !taskHasPOSTMarker(task) || result.TaskID != task.ID || result.ModuleID != task.ModuleID {
		return false
	}
	latest := make(map[string]bool)
	for _, evidence := range result.Evidence {
		if evidence.Kind != "web_post_marker_attempt" {
			continue
		}
		var attempt struct {
			Method          string `json:"method"`
			Path            string `json:"path"`
			PathFingerprint string `json:"path_fingerprint"`
			Parameter       string `json:"parameter"`
			MarkerID        string `json:"marker_id"`
			MarkerMayRemain *bool  `json:"marker_may_remain"`
		}
		if json.Unmarshal([]byte(evidence.Content), &attempt) != nil || !strings.EqualFold(attempt.Method, "POST") || strings.TrimSpace(attempt.MarkerID) == "" {
			continue
		}
		for _, candidate := range task.WebProbeTargets {
			if !strings.EqualFold(strings.TrimSpace(candidate.Method), "POST") || !candidate.MarkerAllowed || candidate.Parameter != attempt.Parameter {
				continue
			}
			endpoint, err := url.Parse(candidate.URL)
			if err != nil || endpoint == nil {
				continue
			}
			pathMatches := attempt.Path != "" && endpoint.Path == attempt.Path
			if attempt.PathFingerprint != "" && shortHash(endpoint.Path) == attempt.PathFingerprint {
				pathMatches = true
			}
			if pathMatches {
				latest[endpoint.Path+"\x00"+candidate.Parameter] = attempt.MarkerMayRemain == nil || *attempt.MarkerMayRemain
			}
		}
	}
	for _, mayRemain := range latest {
		if mayRemain {
			return true
		}
	}
	return false
}

func runAdaptiveWebStages(ctx context.Context, budget *scanFinalizationBudget, store scanPersistenceStore, scanID, engagementID string, attemptNumber int, plan scanner.Plan, adapters map[string]scanner.Adapter, limits scanner.SchedulerLimits, results map[string]scanner.TaskResult, appVersion string) (scanner.Plan, time.Duration, error) {
	if plan.ProfileID != "blackbox-full" {
		return plan, 0, nil
	}
	var persistenceDuration time.Duration
	for _, stage := range []struct {
		name  string
		build func(scanner.Plan, map[string]scanner.TaskResult) ([]scanner.Task, []string)
	}{
		{name: "web-route-discovery", build: func(plan scanner.Plan, results map[string]scanner.TaskResult) ([]scanner.Task, []string) {
			return buildAdaptiveWebRouteStage(plan, results)
		}},
		{name: "authenticated-web-observation", build: buildAdaptiveAuthenticatedTasks},
		{name: "authenticated-function-access", build: buildAdaptiveFunctionAccessTasks},
		{name: "authenticated-object-access", build: buildAdaptiveObjectAccessTasks},
		{name: "web-parameter-validation", build: buildAdaptiveWebValidationTasks},
	} {
		var newTasks []scanner.Task
		var warnings []string
		if slices.Contains(plan.ExcludeModules, stage.name) {
			warnings = []string{adaptiveModuleExclusionReason(stage.name)}
		} else {
			newTasks, warnings = stage.build(plan, results)
		}
		previousWarningCount := len(plan.Warnings)
		plan.Warnings = appendUniqueStrings(plan.Warnings, warnings...)
		newTasks = tasksNotInPlan(plan.Tasks, newTasks)
		if len(newTasks) == 0 {
			if len(plan.Warnings) != previousWarningCount {
				encoded, err := json.Marshal(plan)
				if err != nil {
					return plan, persistenceDuration, fmt.Errorf("encode adaptive %s coverage notes: %w", stage.name, err)
				}
				if err := persistAdaptivePlan(budget, store, scanID, encoded); err != nil {
					return plan, persistenceDuration, fmt.Errorf("persist adaptive %s coverage notes: %w", stage.name, err)
				}
			}
			continue
		}
		plan.Tasks = append(plan.Tasks, newTasks...)
		if plan.ModuleVersions == nil {
			plan.ModuleVersions = make(map[string]string)
		}
		for _, task := range newTasks {
			plan.ModuleVersions[task.ModuleID] = task.ModuleVersion
		}
		encoded, err := json.Marshal(plan)
		if err != nil {
			return plan, persistenceDuration, fmt.Errorf("encode adaptive %s plan: %w", stage.name, err)
		}
		if err := persistAdaptivePlan(budget, store, scanID, encoded); err != nil {
			return plan, persistenceDuration, fmt.Errorf("persist adaptive %s plan: %w", stage.name, err)
		}
		stagePlan := plan
		stagePlan.Tasks = append([]scanner.Task(nil), newTasks...)
		stageDuration, stageErr := scheduleAndPersistStage(ctx, budget, store, scanID, engagementID, attemptNumber, stagePlan, plan, adapters, limits, results, appVersion)
		persistenceDuration += stageDuration
		if stageErr != nil {
			return plan, persistenceDuration, stageErr
		}
	}
	return plan, persistenceDuration, nil
}

func adaptiveModuleExclusionReason(moduleID string) string {
	return fmt.Sprintf("Adaptive module %s was explicitly excluded.", moduleID)
}

func buildAdaptiveAuthenticatedTasks(plan scanner.Plan, results map[string]scanner.TaskResult) ([]scanner.Task, []string) {
	if plan.ProfileID != "blackbox-full" || plan.AuthProfileID == "" || len(plan.AuthActors) == 0 {
		return nil, nil
	}
	const maxAuthenticatedObservationTasks = 256
	routeTasks := make([]scanner.Task, 0)
	for _, task := range plan.Tasks {
		if task.ModuleID != "web-route-discovery" || task.Action != scope.ActionActive || task.Category != "http" || !strings.EqualFold(task.Method, "GET") || !task.Target.Networkable() {
			continue
		}
		result, ok := results[task.ID]
		if !ok || result.TaskID != task.ID || result.ModuleID != task.ModuleID || (result.Status != report.ExecutionCompleted && result.Status != report.ExecutionPartial) {
			continue
		}
		routeTasks = append(routeTasks, task)
	}
	if len(routeTasks) == 0 {
		return nil, []string{"No completed scoped web route inventory was available; authenticated route observations were not scheduled."}
	}

	actors := make([]scanner.AuthActor, 0, len(plan.AuthActors))
	unsupportedActors := 0
	for _, actor := range plan.AuthActors {
		if actor.Type != "bearer-env" && actor.Type != "cookie-env" {
			unsupportedActors++
			continue
		}
		actors = append(actors, actor)
	}
	warnings := make([]string, 0, 2)
	if unsupportedActors > 0 {
		warnings = append(warnings, fmt.Sprintf("%d auth-profile actor(s) use an unsupported authentication type; authenticated route observation was not scheduled for them.", unsupportedActors))
	}
	if len(actors) == 0 {
		return nil, warnings
	}
	sort.Slice(actors, func(i, j int) bool { return actors[i].ID < actors[j].ID })
	tasks := make([]scanner.Task, 0, min(maxAuthenticatedObservationTasks, len(routeTasks)*len(actors)))
	for _, source := range routeTasks {
		for _, actor := range actors {
			if len(tasks) >= maxAuthenticatedObservationTasks {
				warnings = append(warnings, "Authenticated route observation task limit reached; remaining actor/origin combinations were not tested.")
				return tasks, warnings
			}
			task := scanner.Task{
				ID:       adaptiveTaskID("authenticated-web-observation", source.ID, plan.AuthProfileID, actor.ID),
				ModuleID: "authenticated-web-observation", ModuleVersion: "0.1.0", ProfileID: plan.ProfileID,
				Target: source.Target, Port: source.Port, Action: scope.ActionAuthenticated, Method: "GET", Category: "http",
				Rate: source.Rate, Concurrency: source.Concurrency, HostsRequested: source.HostsRequested,
				MaxDiscoveredHosts: source.MaxDiscoveredHosts, MaxResolvedAddresses: source.MaxResolvedAddresses,
				AuthProfileID: plan.AuthProfileID, AuthActorID: actor.ID, AuthActorRole: actor.Role, AuthActorType: actor.Type,
				Preset: source.Preset, Timeout: source.Timeout, AuthorizedScope: source.AuthorizedScope,
			}
			if err := task.AuthorizedScope.Authorize(scope.Request{Host: task.Target.Host, Port: task.Port, Action: task.Action, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
				task.InitialStatus = report.ExecutionDeniedScope
				task.InitialReason = "authenticated route observation is outside the explicitly authorized scope"
			}
			tasks = append(tasks, task)
		}
	}
	return tasks, warnings
}

func buildAdaptiveObjectAccessTasks(plan scanner.Plan, results map[string]scanner.TaskResult) ([]scanner.Task, []string) {
	if plan.ProfileID != "blackbox-full" || plan.AuthProfileID == "" || len(plan.AuthActors) < 2 {
		return nil, nil
	}
	const maxAuthenticatedObjectAccessTasks = 128
	type apiRoute struct {
		path   string
		params map[string]struct{}
	}
	routesByTask := make(map[string]map[string]apiRoute)
	routeTasks := make([]scanner.Task, 0)
	for _, task := range plan.Tasks {
		if task.ModuleID != "web-route-discovery" || task.Action != scope.ActionActive || task.Category != "http" || !strings.EqualFold(task.Method, "GET") || !task.Target.Networkable() {
			continue
		}
		result, ok := results[task.ID]
		if !ok || result.TaskID != task.ID || result.ModuleID != task.ModuleID || result.Target != task.Target.Host || (result.Port > 0 && result.Port != task.Port) || (result.Status != report.ExecutionCompleted && result.Status != report.ExecutionPartial) {
			continue
		}
		routeTasks = append(routeTasks, task)
		routes := make(map[string]apiRoute)
		for _, asset := range result.Assets {
			if asset.Type != "api_operation" {
				continue
			}
			method, _ := asset.Metadata["method"].(string)
			path, _ := asset.Metadata["path"].(string)
			source, _ := asset.Metadata["source"].(string)
			if source != "openapi" || !strings.EqualFold(strings.TrimSpace(method), "GET") || !safeAuthenticatedObjectPath(path, true) {
				continue
			}
			parameters := make(map[string]struct{})
			for _, parameter := range metadataStringList(asset.Metadata["parameters"]) {
				place, name, found := strings.Cut(parameter, ":")
				if found && strings.EqualFold(strings.TrimSpace(place), "path") {
					parameters[strings.TrimSpace(name)] = struct{}{}
				}
			}
			routes[path] = apiRoute{path: path, params: parameters}
		}
		routesByTask[task.ID] = routes
	}
	if len(routeTasks) == 0 {
		return nil, []string{"No completed scoped web route inventory was available; authenticated object-access comparisons were not scheduled."}
	}
	actorsByRole := make(map[string][]scanner.AuthActor)
	unsupportedActors := 0
	for _, actor := range plan.AuthActors {
		if actor.Type != "bearer-env" && actor.Type != "cookie-env" {
			unsupportedActors++
			continue
		}
		actorsByRole[actor.Role] = append(actorsByRole[actor.Role], actor)
	}
	roles := make([]string, 0, len(actorsByRole))
	for role, actors := range actorsByRole {
		if len(actors) > 1 {
			sort.Slice(actors, func(i, j int) bool { return actors[i].ID < actors[j].ID })
			actorsByRole[role] = actors
			roles = append(roles, role)
		}
	}
	sort.Strings(roles)
	warnings := make([]string, 0, 3)
	if unsupportedActors > 0 {
		warnings = append(warnings, fmt.Sprintf("%d auth-profile actor(s) use an unsupported authentication type; object-access comparisons were not scheduled for them.", unsupportedActors))
	}
	if len(roles) == 0 {
		warnings = append(warnings, "At least two supported actors with the same role are required for automatic BOLA comparison; this area was not tested.")
		return nil, warnings
	}

	type objectRoute struct {
		collection string
		detail     string
		parameter  string
		objectSet  string
	}
	tasks := make([]scanner.Task, 0)
	pairedRoutes := 0
	pairedSources := 0
	for _, source := range routeTasks {
		routes := routesByTask[source.ID]
		objectRoutes := make([]objectRoute, 0)
		seenRoutes := make(map[string]struct{})
		for _, detail := range routes {
			collectionPath, parameter, ok := authenticatedObjectDetailRoute(detail.path)
			if !ok {
				continue
			}
			if _, exists := detail.params[parameter]; !exists {
				continue
			}
			if _, exists := routes[collectionPath]; !exists {
				continue
			}
			objectSet := strings.TrimPrefix(collectionPath[strings.LastIndex(collectionPath, "/"):], "/")
			key := collectionPath + "\x00" + detail.path + "\x00" + parameter
			if _, exists := seenRoutes[key]; exists {
				continue
			}
			seenRoutes[key] = struct{}{}
			objectRoutes = append(objectRoutes, objectRoute{collection: collectionPath, detail: detail.path, parameter: parameter, objectSet: objectSet})
		}
		sort.Slice(objectRoutes, func(i, j int) bool {
			if objectRoutes[i].collection != objectRoutes[j].collection {
				return objectRoutes[i].collection < objectRoutes[j].collection
			}
			return objectRoutes[i].detail < objectRoutes[j].detail
		})
		pairedRoutes += len(objectRoutes)
		if len(objectRoutes) > 0 {
			pairedSources++
		}
		for _, objectRoute := range objectRoutes {
			for _, role := range roles {
				for _, owner := range actorsByRole[role] {
					if len(tasks) >= maxAuthenticatedObjectAccessTasks {
						warnings = append(warnings, "Authenticated object-access task limit reached; remaining route/actor comparisons were not tested.")
						return tasks, warnings
					}
					task := scanner.Task{
						ID:       adaptiveTaskID("authenticated-object-access", source.ID, plan.AuthProfileID, owner.ID, objectRoute.collection, objectRoute.detail),
						ModuleID: "authenticated-object-access", ModuleVersion: "0.1.0", ProfileID: plan.ProfileID,
						Target: source.Target, Port: source.Port, Action: scope.ActionAuthenticated, Method: "GET", Category: "http",
						Rate: source.Rate, Concurrency: source.Concurrency, HostsRequested: source.HostsRequested,
						MaxDiscoveredHosts: source.MaxDiscoveredHosts, MaxResolvedAddresses: source.MaxResolvedAddresses,
						AuthProfileID: plan.AuthProfileID, AuthActorID: owner.ID, AuthActorRole: owner.Role, AuthActorType: owner.Type,
						AuthObjectProbes: []scanner.AuthObjectProbe{{ObjectSet: objectRoute.objectSet, CollectionPath: objectRoute.collection, ObjectPathTemplate: objectRoute.detail, PathParameter: objectRoute.parameter}},
						Preset:           source.Preset, Timeout: source.Timeout, AuthorizedScope: source.AuthorizedScope,
					}
					if err := task.AuthorizedScope.Authorize(scope.Request{Host: task.Target.Host, Port: task.Port, Action: task.Action, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
						task.InitialStatus = report.ExecutionDeniedScope
						task.InitialReason = "authenticated object-access comparison is outside the explicitly authorized scope"
					}
					tasks = append(tasks, task)
				}
			}
		}
	}
	if pairedRoutes == 0 {
		warnings = append(warnings, "No supported OpenAPI GET collection/detail route pairs were found; authenticated object-access comparisons were not tested.")
	} else if pairedSources < len(routeTasks) {
		warnings = append(warnings, "Some scoped web origins had no supported OpenAPI GET collection/detail pair; object-access comparisons were not scheduled for those origins.")
	}
	return tasks, warnings
}

func metadataStringList(value any) []string {
	switch values := value.(type) {
	case []string:
		return append([]string(nil), values...)
	case []any:
		result := make([]string, 0, len(values))
		for _, item := range values {
			if text, ok := item.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}

func safeAuthenticatedObjectPath(raw string, allowTemplate bool) bool {
	path := strings.TrimSpace(raw)
	if path == "" || len(path) > 512 || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#%\\") || strings.Contains(path, "//") || strings.Contains(path, "://") {
		return false
	}
	for _, segment := range strings.Split(strings.Trim(path, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			parameter := segment[1 : len(segment)-1]
			if !allowTemplate || len(segment) < 3 || strings.ContainsAny(parameter, "{}") || !validAuthObjectParameter(parameter) || isSensitiveAuthObjectPathSegment(parameter) {
				return false
			}
			continue
		}
		for _, character := range segment {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("._~-", character)) {
				return false
			}
		}
		if isSensitiveAuthObjectPathSegment(segment) {
			return false
		}
	}
	return true
}

func validAuthObjectParameter(value string) bool {
	if len(value) == 0 || len(value) > 64 || !(value[0] >= 'a' && value[0] <= 'z' || value[0] >= 'A' && value[0] <= 'Z') {
		return false
	}
	for _, character := range value[1:] {
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '_') {
			return false
		}
	}
	return true
}

func isSensitiveAuthObjectPathSegment(segment string) bool {
	var normalized strings.Builder
	for index, character := range segment {
		if index > 0 && character >= 'A' && character <= 'Z' {
			previous := segment[index-1]
			if previous >= 'a' && previous <= 'z' || previous >= '0' && previous <= '9' {
				normalized.WriteByte('_')
			}
		}
		normalized.WriteRune(character)
	}
	for _, part := range strings.FieldsFunc(strings.ToLower(normalized.String()), func(r rune) bool { return r == '_' || r == '-' }) {
		switch part {
		case "token", "secret", "password", "passwd", "session", "sid", "auth", "credential", "key", "checkout", "purchase", "payment", "transfer", "delete", "remove", "unsubscribe", "logout", "send", "invite", "confirm", "activate", "update", "edit", "create", "add", "cancel":
			return true
		}
	}
	return false
}

func authenticatedObjectDetailRoute(path string) (collectionPath, parameter string, ok bool) {
	if !safeAuthenticatedObjectPath(path, true) {
		return "", "", false
	}
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) < 2 {
		return "", "", false
	}
	last := segments[len(segments)-1]
	if !strings.HasPrefix(last, "{") || !strings.HasSuffix(last, "}") {
		return "", "", false
	}
	parameter = last[1 : len(last)-1]
	collectionPath = "/" + strings.Join(segments[:len(segments)-1], "/")
	return collectionPath, parameter, safeAuthenticatedObjectPath(collectionPath, false)
}

func applyProfileCoverageNotes(plan *scanner.Plan) {
	if plan == nil || plan.ProfileID != "blackbox-full" {
		return
	}
	plan.Warnings = appendUniqueStrings(plan.Warnings,
		"This profile runs scoped DNS/TLS/HTTP checks, adaptive GET route discovery, and read-only SQLi/XSS checks; approved POST markers require separate scope and resume consent. When --auth-profile provides at least two supported same-role actors and discovery finds a supported OpenAPI GET collection/detail pair, PENTAGRA performs bounded cross-actor comparisons and reports only unverified BOLA candidates when an object absent from a peer collection returns the same identifier and canonical response. Ownership policy cannot be inferred. BFLA comparisons require explicit function_access rules and exact GET routes backed by scoped OpenAPI or safe same-origin crawler evidence; allowed-role success and denied-role success or explicit denial are rechecked; other functions remain not tested. Active ZAP rules and non-web protocol-specific audits remain not tested.")
}

func buildAdaptiveWebRouteStage(plan scanner.Plan, results map[string]scanner.TaskResult) ([]scanner.Task, []string) {
	tasks := buildAdaptiveWebRouteTasks(plan, results)
	if plan.ProfileID == "blackbox-full" && len(tasks) == 0 {
		return tasks, []string{"No scoped HTTP service evidence was available; route discovery and parameter validation were not scheduled."}
	}
	return tasks, nil
}

func persistAdaptivePlan(budget *scanFinalizationBudget, store scanPersistenceStore, scanID string, encoded []byte) error {
	if budget == nil {
		return store.UpdateScanPlan(context.Background(), scanID, encoded)
	}
	ctx, cancel := budget.Context()
	defer cancel()
	return store.UpdateScanPlan(ctx, scanID, encoded)
}

func buildAdaptiveWebValidationTasks(plan scanner.Plan, results map[string]scanner.TaskResult) ([]scanner.Task, []string) {
	return buildAdaptiveWebValidationTasksWithPost(plan, results, plan.PostConsentGranted)
}

func buildAdaptiveWebValidationTasksWithPost(plan scanner.Plan, results map[string]scanner.TaskResult, includePreviouslyAuthorizedPOST bool) ([]scanner.Task, []string) {
	tasks := make([]scanner.Task, 0)
	warnings := make([]string, 0)
	if plan.ProfileID != "blackbox-full" {
		return tasks, warnings
	}
	for _, discovery := range plan.Tasks {
		if discovery.ModuleID != "web-route-discovery" {
			continue
		}
		result, ok := results[discovery.ID]
		if !ok || result.TaskID != discovery.ID || result.ModuleID != discovery.ModuleID {
			continue
		}
		if result.Status != report.ExecutionCompleted && result.Status != report.ExecutionPartial {
			continue
		}
		validation := scanner.BuildWebParameterValidationPlan(discovery, []scanner.TaskResult{result})
		if validation.SkippedCandidates > 0 {
			warnings = append(warnings, fmt.Sprintf("web parameter validation skipped %d discovered candidate(s) by the GET-only, path-safety, scope, and candidate-limit policies.", validation.SkippedCandidates))
		}
		if validation.Status == report.ExecutionDeniedScope {
			warnings = append(warnings, "Web parameter validation was denied by the authorized scope.")
			continue
		}
		if validation.Status == report.ExecutionFailedStart {
			warnings = append(warnings, "Web parameter validation could not be planned because discovery controls were invalid.")
			continue
		}
		if len(validation.Tasks) == 0 {
			if validation.Reason != "" {
				warnings = append(warnings, "Web parameter validation was not scheduled because no eligible safe GET parameters were found.")
			}
		} else {
			for index := range validation.Tasks {
				validation.Tasks[index].ModuleVersion = "0.1.0"
			}
			if validation.Truncated {
				warnings = append(warnings, "Web parameter validation is partial because the candidate limit was reached.")
			}
			tasks = append(tasks, validation.Tasks...)
		}

		postPlanConsent := plan.PostConsentGranted || includePreviouslyAuthorizedPOST
		postValidation := scanner.BuildWebPostMarkerPlan(discovery, []scanner.TaskResult{result}, postPlanConsent, plan.PostRouteApprovals)
		if postValidation.SkippedCandidates > 0 {
			warnings = append(warnings, fmt.Sprintf("web POST marker validation skipped %d discovered form candidate(s) by field-safety, path-safety, exact-route approval, scope, or candidate-limit policies.", postValidation.SkippedCandidates))
		}
		if postValidation.Status == report.ExecutionDeniedScope {
			warnings = append(warnings, "Web POST marker validation was denied by the authorized scope.")
			continue
		}
		if postValidation.Status == report.ExecutionFailedStart {
			warnings = append(warnings, "Web POST marker validation could not be planned because discovery controls were invalid.")
			continue
		}
		if len(postValidation.Tasks) == 0 {
			if !plan.PostConsentGranted && !includePreviouslyAuthorizedPOST && hasDiscoveredPOSTForm(result.Assets) {
				warnings = append(warnings, "Discovered POST forms were not tested. Review the saved route inventory, then resume with --allow-post and an exact --allow-post-route.")
			} else if plan.PostConsentGranted && len(plan.PostRouteApprovals) == 0 && hasDiscoveredPOSTForm(result.Assets) {
				warnings = append(warnings, "Discovered POST forms were not tested because no exact --allow-post-route path was selected.")
			} else if postPlanConsent && len(plan.PostRouteApprovals) > 0 && postValidation.SkippedCandidates > 0 && hasDiscoveredPOSTForm(result.Assets) {
				warnings = append(warnings, "No approved POST route matched an eligible discovered form; no POST request was sent.")
			}
			continue
		}
		for index := range postValidation.Tasks {
			postValidation.Tasks[index].ModuleVersion = "0.1.0"
			postValidation.Tasks[index].PostConsent = plan.PostConsentGranted
		}
		if includePreviouslyAuthorizedPOST && !plan.PostConsentGranted {
			warnings = append(warnings, "Previously planned POST marker tasks require fresh --allow-post and exact --allow-post-route approval before they can run.")
		}
		if postValidation.Truncated {
			warnings = append(warnings, "Web POST marker validation is partial because the form candidate limit was reached.")
		}
		if plan.PostConsentGranted {
			warnings = append(warnings, "A plain POST marker may remain as a test record; its marker ID and outcome are recorded in evidence.")
		}
		tasks = append(tasks, postValidation.Tasks...)
	}
	return tasks, warnings
}

func hasDiscoveredPOSTForm(assets []report.Asset) bool {
	for _, asset := range assets {
		method, _ := asset.Metadata["method"].(string)
		if asset.Type == "web_form" && strings.EqualFold(strings.TrimSpace(method), "POST") {
			return true
		}
	}
	return false
}

func restoreAdaptiveWebTasks(savedPlan, storedPlan scanner.Plan, storedTasks []storage.StoredScanTask, currentScope scope.Scope) ([]scanner.Task, []string, error) {
	records := make(map[string]storage.StoredScanTask, len(storedTasks))
	for _, stored := range storedTasks {
		if _, exists := records[stored.ID]; exists {
			return nil, nil, fmt.Errorf("saved scan contains duplicate task record %q", stored.ID)
		}
		records[stored.ID] = stored
	}
	staticIDs := make(map[string]struct{}, len(savedPlan.Tasks))
	for _, task := range savedPlan.Tasks {
		staticIDs[task.ID] = struct{}{}
	}
	persistedAdaptiveIDs := make(map[string]struct{})
	hasSavedAdaptiveWork := false
	for _, task := range storedPlan.Tasks {
		if _, isStatic := staticIDs[task.ID]; isStatic {
			continue
		}
		if task.ModuleID == "web-route-discovery" || task.ModuleID == "authenticated-web-observation" || task.ModuleID == "authenticated-function-access" || task.ModuleID == "authenticated-object-access" || task.ModuleID == "web-parameter-validation" {
			persistedAdaptiveIDs[task.ID] = struct{}{}
			hasSavedAdaptiveWork = true
		}
	}
	if savedPlan.ProfileID != "blackbox-full" && !hasSavedAdaptiveWork {
		return nil, nil, nil
	}
	results := make(map[string]scanner.TaskResult)
	for _, task := range savedPlan.Tasks {
		if task.ModuleID != "http-analysis" {
			continue
		}
		stored, exists := records[task.ID]
		if !exists {
			continue
		}
		result, available, err := decodeStoredTaskResult(stored, task)
		if err != nil {
			return nil, nil, fmt.Errorf("saved HTTP discovery task %q: %w", task.ID, err)
		}
		if available {
			results[task.ID] = result
		}
	}

	rebuildPlan := savedPlan
	legacyAdaptiveWork := savedPlan.ProfileID != "blackbox-full"
	if legacyAdaptiveWork {
		// Earlier versions generated adaptive work for all profiles. Resume only
		// tasks already recorded in that checkpoint, then reauthorize them below.
		rebuildPlan.ProfileID = "blackbox-full"
	}
	generatedRouteTasks, routeWarnings := buildAdaptiveWebRouteStage(rebuildPlan, results)
	if legacyAdaptiveWork {
		for index := range generatedRouteTasks {
			generatedRouteTasks[index].ProfileID = savedPlan.ProfileID
		}
	}
	routeTasks := make([]scanner.Task, 0)
	for _, task := range savedPlan.Tasks {
		if task.ModuleID == "web-route-discovery" {
			routeTasks = append(routeTasks, task)
		}
	}
	generatedRouteTasks = tasksNotInPlan(routeTasks, generatedRouteTasks)
	routeTasks = append(routeTasks, generatedRouteTasks...)
	for _, task := range routeTasks {
		stored, exists := records[task.ID]
		if !exists {
			continue
		}
		result, available, err := decodeStoredTaskResult(stored, task)
		if err != nil {
			return nil, nil, fmt.Errorf("saved route-discovery task %q: %w", task.ID, err)
		}
		if available {
			results[task.ID] = result
		}
	}

	postRoutesToRebuild := append([]string(nil), savedPlan.PostRouteApprovals...)
	postRoutesToRebuild = append(postRoutesToRebuild, storedPOSTMarkerRoutes(storedPlan.Tasks)...)
	postRoutesToRebuild, normalizeErr := scanner.NormalizePOSTRouteApprovals(postRoutesToRebuild)
	if normalizeErr != nil {
		return nil, nil, errors.New("saved POST marker route plan is invalid")
	}
	validationPlan := scanner.Plan{ProfileID: rebuildPlan.ProfileID, PostConsentGranted: savedPlan.PostConsentGranted, PostRouteApprovals: postRoutesToRebuild, Tasks: routeTasks}
	validationTasks, warnings := buildAdaptiveWebValidationTasksWithPost(validationPlan, results, storedPlan.PostConsentGranted || savedPlan.PostConsentGranted)
	warnings = appendUniqueStrings(routeWarnings, warnings...)
	authenticatedPlan := rebuildPlan
	authenticatedPlan.Tasks = routeTasks
	authenticatedTasks, authenticatedWarnings := buildAdaptiveAuthenticatedTasks(authenticatedPlan, results)
	warnings = appendUniqueStrings(warnings, authenticatedWarnings...)
	for _, task := range authenticatedTasks {
		stored, exists := records[task.ID]
		if !exists {
			continue
		}
		result, available, err := decodeStoredTaskResult(stored, task)
		if err != nil {
			return nil, nil, fmt.Errorf("saved authenticated route observation task %q: %w", task.ID, err)
		}
		if available {
			results[task.ID] = result
		}
	}
	authenticatedPlan.Tasks = append(append([]scanner.Task(nil), routeTasks...), authenticatedTasks...)
	functionAccessTasks, functionAccessWarnings := buildAdaptiveFunctionAccessTasks(authenticatedPlan, results)
	warnings = appendUniqueStrings(warnings, functionAccessWarnings...)
	objectAccessTasks, objectAccessWarnings := buildAdaptiveObjectAccessTasks(authenticatedPlan, results)
	warnings = appendUniqueStrings(warnings, objectAccessWarnings...)
	derived := append([]scanner.Task(nil), generatedRouteTasks...)
	derived = append(derived, authenticatedTasks...)
	derived = append(derived, functionAccessTasks...)
	derived = append(derived, objectAccessTasks...)
	derived = append(derived, validationTasks...)
	if legacyAdaptiveWork {
		// Do not introduce new adaptive work while resuming a legacy profile.
		// Only tasks already present in that saved checkpoint may continue.
		preserved := derived[:0]
		for _, task := range derived {
			if _, recorded := persistedAdaptiveIDs[task.ID]; recorded {
				preserved = append(preserved, task)
			}
		}
		derived = preserved
	}
	derivedByID := make(map[string]scanner.Task, len(derived))
	for _, task := range derived {
		derivedByID[task.ID] = task
	}
	for _, stored := range storedPlan.Tasks {
		if _, isStatic := staticIDs[stored.ID]; isStatic {
			continue
		}
		rebuilt, exists := derivedByID[stored.ID]
		if !exists || stored.ModuleID != rebuilt.ModuleID {
			return nil, nil, fmt.Errorf("saved adaptive task %q cannot be rebuilt from its recorded discovery evidence", stored.ID)
		}
		if !sameAdaptiveTaskRequestPlan(stored, rebuilt) {
			return nil, nil, fmt.Errorf("saved adaptive task %q does not match its rebuilt safe request plan", stored.ID)
		}
	}
	derived = slices.DeleteFunc(derived, func(task scanner.Task) bool {
		_, recorded := persistedAdaptiveIDs[task.ID]
		return !recorded && slices.Contains(savedPlan.ExcludeModules, task.ModuleID)
	})
	for index := range derived {
		derived[index].Rate = minPositive(derived[index].Rate, currentScope.Policy.MaxRate)
		derived[index].Concurrency = minPositive(derived[index].Concurrency, currentScope.Policy.MaxConcurrency)
		derived[index].InitialStatus = ""
		derived[index].InitialReason = ""
		if slices.Contains(savedPlan.ExcludeModules, derived[index].ModuleID) {
			derived[index].InitialStatus = report.ExecutionDeniedScope
			derived[index].InitialReason = adaptiveModuleExclusionReason(derived[index].ModuleID)
			continue
		}
		if taskHasPOSTMarker(derived[index]) {
			postPath := postMarkerTaskPath(derived[index])
			if !savedPlan.PostConsentGranted || !postRouteApproved(savedPlan.PostRouteApprovals, postPath) {
				derived[index].PostConsent = false
				derived[index].InitialStatus = report.ExecutionDeniedScope
				derived[index].InitialReason = "fresh POST consent and exact route approval were not supplied for this resume"
				continue
			}
		}
		if err := currentScope.Authorize(scope.Request{Host: derived[index].Target.Host, Port: derived[index].Port, Action: derived[index].Action, Category: derived[index].Category, Method: derived[index].Method, Rate: derived[index].Rate, Concurrency: derived[index].Concurrency, HostsRequested: max(1, derived[index].HostsRequested), At: time.Now()}); err != nil {
			derived[index].InitialStatus = report.ExecutionDeniedScope
			derived[index].InitialReason = "adaptive task is no longer authorized by the current scope"
			continue
		}
		if taskHasPOSTMarker(derived[index]) {
			if err := currentScope.Authorize(scope.Request{Host: derived[index].Target.Host, Port: derived[index].Port, Action: scope.ActionActive, Category: "http", Method: "POST", ConfirmPost: true, Rate: derived[index].Rate, Concurrency: derived[index].Concurrency, HostsRequested: max(1, derived[index].HostsRequested), At: time.Now()}); err != nil {
				derived[index].PostConsent = false
				derived[index].InitialStatus = report.ExecutionDeniedScope
				derived[index].InitialReason = "POST marker is no longer authorized by the current scope"
				continue
			}
		}
		derived[index].AuthorizedScope = currentScope
	}
	return derived, warnings, nil
}

func sameAdaptiveTaskRequestPlan(stored, rebuilt scanner.Task) bool {
	// Consent and per-resume authorization outcomes are transient execution
	// state. They must not make an otherwise identical persisted request shape
	// impossible to reauthorize on a later resume.
	stored.PostConsent = false
	stored.InitialStatus = ""
	stored.InitialReason = ""
	rebuilt.PostConsent = false
	rebuilt.InitialStatus = ""
	rebuilt.InitialReason = ""
	if stored.ModuleID == "authenticated-function-access" && stored.ModuleVersion == "0.1.0" && rebuilt.ModuleVersion == "0.2.0" && len(stored.AuthFunctionProbes) == len(rebuilt.AuthFunctionProbes) {
		legacyProbeShape := true
		for index := range stored.AuthFunctionProbes {
			if stored.AuthFunctionProbes[index].RouteEvidenceSource != "" || rebuilt.AuthFunctionProbes[index].RouteEvidenceSource == "" {
				legacyProbeShape = false
				break
			}
		}
		if legacyProbeShape {
			stored.ModuleVersion = rebuilt.ModuleVersion
			for index := range stored.AuthFunctionProbes {
				stored.AuthFunctionProbes[index].RouteEvidenceSource = rebuilt.AuthFunctionProbes[index].RouteEvidenceSource
			}
		}
	}
	storedJSON, storedErr := json.Marshal(stored)
	rebuiltJSON, rebuiltErr := json.Marshal(rebuilt)
	return storedErr == nil && rebuiltErr == nil && string(storedJSON) == string(rebuiltJSON)
}

func tasksNotInPlan(existing, candidates []scanner.Task) []scanner.Task {
	byID := make(map[string]struct{}, len(existing))
	for _, task := range existing {
		byID[task.ID] = struct{}{}
	}
	result := make([]scanner.Task, 0, len(candidates))
	for _, task := range candidates {
		if _, exists := byID[task.ID]; exists {
			continue
		}
		byID[task.ID] = struct{}{}
		result = append(result, task)
	}
	return result
}

func appendUniqueStrings(current []string, values ...string) []string {
	seen := make(map[string]struct{}, len(current)+len(values))
	result := append([]string(nil), current...)
	for _, value := range current {
		seen[value] = struct{}{}
	}
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func buildScanReport(scanID, profileID string, plan scanner.Plan, results map[string]scanner.TaskResult, appVersions ...string) report.Report {
	resultList := make([]scanner.TaskResult, 0, len(results))
	plannedTasks := make(map[string]scanner.Task, len(plan.Tasks))
	for _, task := range plan.Tasks {
		plannedTasks[task.ID] = task
	}
	for _, result := range results {
		if result.ModuleID != "" {
			task, exists := plannedTasks[result.TaskID]
			if !exists {
				task = scanner.Task{ID: result.TaskID, ModuleID: result.ModuleID}
			}
			result = scanner.EnsureTaskChecks(task, result)
		}
		resultList = append(resultList, result)
	}
	sort.Slice(resultList, func(i, j int) bool { return resultList[i].TaskID < resultList[j].TaskID })
	appVersion := "unknown"
	if len(appVersions) > 0 && strings.TrimSpace(appVersions[0]) != "" {
		appVersion = security.Redact(strings.TrimSpace(appVersions[0]))
	}
	moduleVersions := moduleVersionsForResults(resultList)
	toolSnapshots := toolSnapshotsForResults(resultList)
	toolVersions := map[string]string{
		"penta":                appVersion,
		"report_schema":        report.ReportSchemaVersion,
		"configuration_schema": "unknown",
		"normalization_schema": "unknown",
	}
	for moduleID, version := range moduleVersions {
		toolVersions["module/"+moduleID] = version
	}
	for _, tool := range toolSnapshots {
		if tool.UsageStatus == report.ToolUsageUsed {
			toolVersions[tool.ToolID] = tool.DetectedVersion
		}
	}
	restrictions := cloneScopeRestrictions(plan.ScopeRestrictions)
	if restrictions != nil {
		restrictions.PostConsent = plan.PostConsentGranted
	}
	result := report.Report{
		ID: scanID, Title: "PENTAGRA Audit Report", Summary: fmt.Sprintf("Orchestrated scan for profile %s", profileID),
		GeneratedAt: time.Now().UTC(),
		Scope: report.AuditScope{
			Engagement: security.Redact(plan.EngagementName), Targets: targetLabels(plan.Targets), Exclusions: append([]string(nil), plan.ScopeExclusions...),
			Restrictions: restrictions, Grants: plan.ScopeGrants, ResumeScope: plan.ResumeScope,
		},
		Methodology:     []string{"Selected modules were executed through the PENTA Tool Manager with the saved authorization scope."},
		ExecutionStatus: scanExecutionOutcome(len(plan.Tasks), resultList),
		ToolVersions:    toolVersions, Tools: toolSnapshots,
		Reproducibility: report.Reproducibility{
			EngagementID: plan.EngagementID, AttemptNumber: plan.ExecutionAttempt, ScopeReference: plan.ScopeReference,
			ProfileReference: profileID, ModuleVersions: moduleVersions,
			ConfigurationDigest: scanConfigurationDigest(plan),
		},
		Warnings: append([]string(nil), plan.Warnings...),
	}
	setReproducibilityTimes(&result, plan, resultList, len(results) >= len(plan.Tasks) && len(plan.Tasks) > 0)
	assetIndex := make(map[string]int)
	evidenceSeen := make(map[string]bool)
	findingIndex := make(map[string]int)
	relationIndex := make(map[string]int)
	for _, task := range resultList {
		result.ModuleExecutions = append(result.ModuleExecutions, report.ModuleExecution{
			ID: task.TaskID, ModuleID: task.ModuleID, ModuleVersion: taskVersionOrUnknown(task.ModuleVersion), ToolID: moduleToolID(task.ModuleID), Status: task.Status,
			Reason: task.Reason, Failure: task.Failure, StartedAt: task.StartedAt, CompletedAt: task.CompletedAt, DurationMS: task.DurationMS,
			ParsingDurationNS: int64(task.ParsingDuration), NormalizationDurationNS: int64(task.NormalizationDuration),
			Processes: append([]report.ProcessExecution(nil), task.ProcessExecutions...),
			Checks:    append([]report.CheckResult(nil), task.Checks...),
		})
		lastExecution := &result.ModuleExecutions[len(result.ModuleExecutions)-1]
		if len(lastExecution.Checks) > 0 {
			coverage := report.SummarizeCoverage(lastExecution.Checks)
			lastExecution.Coverage = &coverage
		}
		for _, evidence := range task.Evidence {
			if evidence.ID == "" {
				evidence.ID = stableReportID("evidence", evidence.Kind, evidence.SourceTool, evidence.Content, evidence.Summary)
			}
			if !evidenceSeen[evidence.ID] {
				evidenceSeen[evidence.ID] = true
				result.Evidence = append(result.Evidence, evidence)
			}
		}
		for _, asset := range task.Assets {
			if asset.ID == "" {
				asset.ID = stableReportID("asset", asset.Type, asset.Name, asset.Address)
			}
			if index, ok := assetIndex[asset.ID]; ok {
				result.Assets[index].EvidenceIDs = mergeStrings(result.Assets[index].EvidenceIDs, asset.EvidenceIDs)
				result.Assets[index].Services = mergeServices(result.Assets[index].Services, asset.Services)
				continue
			}
			assetIndex[asset.ID] = len(result.Assets)
			result.Assets = append(result.Assets, asset)
		}
		taskFindingIDs := make(map[string]string, len(task.Findings))
		for _, finding := range task.Findings {
			originalID := finding.ID
			key := findingKey(finding)
			if finding.ID == "" {
				finding.ID = stableReportID("finding", key)
			}
			if index, exists := findingIndex[key]; exists {
				result.Findings[index] = mergeTaskFindings([]report.Finding{result.Findings[index]}, []report.Finding{finding})[0]
				if originalID != "" {
					taskFindingIDs[originalID] = result.Findings[index].ID
				}
				taskFindingIDs[finding.ID] = result.Findings[index].ID
			} else {
				findingIndex[key] = len(result.Findings)
				result.Findings = append(result.Findings, finding)
				if originalID != "" {
					taskFindingIDs[originalID] = finding.ID
				}
				taskFindingIDs[finding.ID] = finding.ID
			}
		}
		for _, relation := range task.Relations {
			if canonicalID := taskFindingIDs[relation.FromID]; canonicalID != "" {
				relation.FromID = canonicalID
			}
			if canonicalID := taskFindingIDs[relation.ToID]; canonicalID != "" {
				relation.ToID = canonicalID
			}
			if relation.ID == "" {
				relation.ID = stableReportID("relation", relation.FromID, relation.ToID, string(relation.Type), relation.Source)
			}
			key := relationKey(relation)
			if index, exists := relationIndex[key]; exists {
				result.Relations[index] = mergeTaskRelations([]report.Relation{result.Relations[index]}, []report.Relation{relation})[0]
			} else {
				relationIndex[key] = len(result.Relations)
				result.Relations = append(result.Relations, relation)
			}
		}
	}
	for _, task := range plan.Tasks {
		if _, recorded := results[task.ID]; recorded {
			continue
		}
		status, reason := task.InitialStatus, task.InitialReason
		if status == "" {
			status, reason = report.ExecutionPending, "No outcome recorded yet."
		} else if reason == "" {
			reason = "execution prerequisite was unavailable"
		}
		checks := scanner.EnsureTaskChecks(task, scanner.TaskResult{ModuleID: task.ModuleID, Status: status, Reason: reason}).Checks
		coverage := report.SummarizeCoverage(checks)
		result.ModuleExecutions = append(result.ModuleExecutions, report.ModuleExecution{
			ID: task.ID, ModuleID: task.ModuleID, ModuleVersion: taskVersionOrUnknown(task.ModuleVersion),
			Status: status, Reason: reason, Checks: checks, Coverage: &coverage,
		})
	}
	if len(result.ModuleExecutions) > len(resultList) {
		sort.Slice(result.ModuleExecutions, func(i, j int) bool {
			return result.ModuleExecutions[i].ID < result.ModuleExecutions[j].ID
		})
	}
	result.Coverage = report.AggregateCoverage(result.ModuleExecutions)
	return result
}

func cloneScopeRestrictions(input *report.ScopeRestrictions) *report.ScopeRestrictions {
	if input == nil {
		return nil
	}
	result := *input
	result.AllowedPorts = append([]int(nil), input.AllowedPorts...)
	result.AllowedMethods = append([]string(nil), input.AllowedMethods...)
	result.AllowedCategories = append([]string(nil), input.AllowedCategories...)
	result.TimeWindows = append([]report.ScopeTimeWindow(nil), input.TimeWindows...)
	return &result
}

func decodeStoredTaskResult(stored storage.StoredScanTask, expected scanner.Task) (scanner.TaskResult, bool, error) {
	if len(stored.ResultJSON) == 0 {
		return scanner.TaskResult{}, false, nil
	}
	var result scanner.TaskResult
	if err := json.Unmarshal(stored.ResultJSON, &result); err != nil {
		return scanner.TaskResult{}, false, fmt.Errorf("decode task result: %w", err)
	}
	if result.TaskID != stored.ID || result.TaskID != expected.ID || result.ModuleID != stored.ModuleID || result.ModuleID != expected.ModuleID || string(result.Status) != stored.Status {
		return scanner.TaskResult{}, false, fmt.Errorf("task result identity or status does not match its record and validated plan")
	}
	return result, true, nil
}

func mayReuseTaskCheckpoint(configurationCompatible, currentlyAuthorized bool) bool {
	return configurationCompatible && currentlyAuthorized
}

func checkpointConfigurationCompatible(storedPlan, currentPlan scanner.Plan, savedReport *report.Report) bool {
	storedDigest := scanConfigurationDigest(storedPlan)
	if savedReport != nil && len(savedReport.Reproducibility.ConfigurationDigest) == sha256.Size*2 {
		storedDigest = savedReport.Reproducibility.ConfigurationDigest
	}
	return storedDigest == scanConfigurationDigest(currentPlan)
}

func checkpointSchemaCompatible(attemptSchemaVersion string, savedReport *report.Report) bool {
	currentSchemaVersion := report.ReportSchemaVersion
	attemptSchemaVersion = strings.TrimSpace(attemptSchemaVersion)
	reportSchemaVersion := ""
	if savedReport != nil {
		reportSchemaVersion = strings.TrimSpace(savedReport.ToolVersions["report_schema"])
	}
	for _, version := range []string{attemptSchemaVersion, reportSchemaVersion} {
		if version != "" && version != "legacy" && version != "unknown" && version != currentSchemaVersion {
			return false
		}
	}
	return attemptSchemaVersion == currentSchemaVersion || reportSchemaVersion == currentSchemaVersion
}

func scanExecutionOutcome(plannedTasks int, results []scanner.TaskResult) report.ExecutionStatus {
	if plannedTasks < 1 && len(results) == 0 {
		return ""
	}
	if len(results) < plannedTasks {
		return report.ExecutionRunning
	}
	allCompleted := len(results) > 0
	for _, result := range results {
		if result.Status == report.ExecutionCancelled {
			return report.ExecutionCancelled
		}
		if result.Status != report.ExecutionCompleted {
			allCompleted = false
		}
	}
	if allCompleted {
		return report.ExecutionCompleted
	}
	return report.ExecutionPartial
}

func moduleVersionsForResults(results []scanner.TaskResult) map[string]string {
	versionsByModule := make(map[string]map[string]struct{})
	for _, task := range results {
		if task.ModuleID == "" {
			continue
		}
		version := taskVersionOrUnknown(task.ModuleVersion)
		if versionsByModule[task.ModuleID] == nil {
			versionsByModule[task.ModuleID] = make(map[string]struct{})
		}
		versionsByModule[task.ModuleID][version] = struct{}{}
	}
	result := make(map[string]string, len(versionsByModule))
	for moduleID, versions := range versionsByModule {
		if len(versions) > 1 {
			result[moduleID] = "mixed"
			continue
		}
		for version := range versions {
			result[moduleID] = version
		}
	}
	return result
}

func taskVersionOrUnknown(version string) string {
	if strings.TrimSpace(version) == "" {
		return "unknown"
	}
	return security.Redact(strings.TrimSpace(version))
}

func toolSnapshotsForResults(results []scanner.TaskResult) []report.ToolSnapshot {
	byID := make(map[string]report.ToolSnapshot)
	addSnapshot := func(candidate report.ToolSnapshot) {
		toolID := strings.TrimSpace(candidate.ToolID)
		if toolID == "" {
			return
		}
		candidate.ToolID = security.Redact(toolID)
		if strings.TrimSpace(candidate.DisplayName) == "" {
			candidate.DisplayName = candidate.ToolID
		} else {
			candidate.DisplayName = security.Redact(strings.TrimSpace(candidate.DisplayName))
		}
		if strings.TrimSpace(candidate.DetectedVersion) == "" {
			candidate.DetectedVersion = "unknown"
		} else {
			candidate.DetectedVersion = security.Redact(strings.TrimSpace(candidate.DetectedVersion))
		}
		if candidate.VersionDetectionStatus == "" {
			candidate.VersionDetectionStatus = report.VersionDetectionUnknown
		}
		if candidate.Availability == "" {
			candidate.Availability = report.ToolAvailabilityUnknown
		}
		if candidate.UsageStatus == "" {
			candidate.UsageStatus = report.ToolUsageNotUsed
		}
		candidate.DetectionError = security.Redact(candidate.DetectionError)
		if existing, exists := byID[candidate.ToolID]; exists {
			if existing.DetectedVersion != candidate.DetectedVersion && existing.DetectedVersion != "unknown" && candidate.DetectedVersion != "unknown" {
				existing.DetectedVersion = "unknown"
				existing.VersionDetectionStatus = report.VersionDetectionConflicted
				existing.DetectionError = "multiple executions reported different tool versions"
			} else if existing.DetectedVersion == "unknown" && candidate.DetectedVersion != "unknown" && existing.VersionDetectionStatus != report.VersionDetectionConflicted {
				existing.DetectedVersion = candidate.DetectedVersion
				existing.VersionDetectionStatus = candidate.VersionDetectionStatus
			}
			if candidate.UsageStatus == report.ToolUsageUsed {
				existing.UsageStatus = report.ToolUsageUsed
				existing.Availability = report.ToolAvailabilityAvailable
			}
			if existing.DetectionError == "" {
				existing.DetectionError = candidate.DetectionError
			}
			byID[candidate.ToolID] = existing
		} else {
			byID[candidate.ToolID] = candidate
		}
	}
	for _, task := range results {
		for _, process := range task.ProcessExecutions {
			toolID := strings.TrimSpace(process.ToolID)
			if toolID == "" {
				continue
			}
			name := strings.TrimSpace(process.ToolName)
			if name == "" {
				name = toolID
			}
			version := strings.TrimSpace(process.ToolVersion)
			if version == "" {
				version = "unknown"
			}
			versionStatus := process.VersionDetectionStatus
			if versionStatus == "" {
				versionStatus = report.VersionDetectionUnknown
				if version != "unknown" {
					versionStatus = report.VersionDetectionDetected
				}
			}
			availability := process.Availability
			if availability == "" {
				availability = report.ToolAvailabilityUnknown
				if process.ProcessStartedAt != nil {
					availability = report.ToolAvailabilityAvailable
				} else if process.Status == report.ExecutionSkippedMissingTool || process.Status == report.ExecutionSkippedUnverifiedTool {
					availability = report.ToolAvailabilityUnavailable
				}
			}
			usage := process.UsageStatus
			if usage == "" {
				usage = report.ToolUsageNotUsed
				if process.ProcessStartedAt != nil {
					usage = report.ToolUsageUsed
				}
			}
			candidate := report.ToolSnapshot{
				ToolID: toolID, DisplayName: security.Redact(name), DetectedVersion: security.Redact(version),
				VersionDetectionStatus: versionStatus, Availability: availability,
				DetectionError: security.Redact(process.DetectionError), UsageStatus: usage,
			}
			addSnapshot(candidate)
		}
		for _, candidate := range task.ToolSnapshots {
			addSnapshot(candidate)
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result := make([]report.ToolSnapshot, 0, len(ids))
	for _, id := range ids {
		result = append(result, byID[id])
	}
	return result
}

func scanConfigurationDigest(plan scanner.Plan) string {
	canonical := plan
	canonical.ExecutionAttempt = 0
	canonical.Warnings = nil
	canonical.PostConsentGranted = false
	canonical.Tasks = make([]scanner.Task, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if plan.ProfileID == "blackbox-full" && isAdaptiveBlackboxModule(task.ModuleID) {
			continue
		}
		canonical.Tasks = append(canonical.Tasks, task)
	}
	if plan.ProfileID == "blackbox-full" {
		for moduleID := range canonical.ModuleVersions {
			if isAdaptiveBlackboxModule(moduleID) {
				delete(canonical.ModuleVersions, moduleID)
			}
		}
	}
	for index := range canonical.Tasks {
		canonical.Tasks[index].ID = ""
		canonical.Tasks[index].Dependencies = nil
		canonical.Tasks[index].InitialStatus = ""
		canonical.Tasks[index].InitialReason = ""
	}
	encoded, _ := json.Marshal(canonical)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func isAdaptiveBlackboxModule(moduleID string) bool {
	switch moduleID {
	case "web-route-discovery", "authenticated-web-observation", "authenticated-object-access", "authenticated-function-access", "web-parameter-validation":
		return true
	default:
		return false
	}
}

func setReproducibilityTimes(output *report.Report, plan scanner.Plan, results []scanner.TaskResult, complete bool) {
	if output == nil {
		return
	}
	var started, completed time.Time
	for _, task := range results {
		if !task.StartedAt.IsZero() && (started.IsZero() || task.StartedAt.Before(started)) {
			started = task.StartedAt
		}
		if !task.CompletedAt.IsZero() && (completed.IsZero() || task.CompletedAt.After(completed)) {
			completed = task.CompletedAt
		}
	}
	if started.IsZero() && len(results) == 0 && len(plan.Tasks) == 0 {
		return
	}
	if !started.IsZero() {
		output.Reproducibility.ExecutionStartedAt = &started
	}
	if complete && !completed.IsZero() {
		output.Reproducibility.ExecutionCompletedAt = &completed
	}
}

func scopeReference(scopeYAML string) string {
	digest := sha256.Sum256([]byte(scopeYAML))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func mergeServices(existing, incoming []report.Service) []report.Service {
	seen := make(map[string]bool, len(existing))
	for _, service := range existing {
		seen[serviceIdentity(service)] = true
	}
	for _, service := range incoming {
		key := serviceIdentity(service)
		if !seen[key] {
			seen[key] = true
			existing = append(existing, service)
		}
	}
	return existing
}

func serviceIdentity(service report.Service) string {
	if service.ID != "" {
		return service.ID
	}
	return fmt.Sprintf("%s|%d|%s|%s", service.Protocol, service.Port, service.Name, service.State)
}

func mergeStrings(existing, incoming []string) []string {
	merged := append([]string(nil), existing...)
	seen := make(map[string]bool, len(merged))
	for _, item := range merged {
		seen[item] = true
	}
	for _, item := range incoming {
		if item != "" && !seen[item] {
			seen[item] = true
			merged = append(merged, item)
		}
	}
	return merged
}

func writeScanResultWithResumeNotice(cmd *cobra.Command, scanReport report.Report, outputPath string, jsonOutput bool, status string, resumableTasks int, estimate *scanner.PlanWorkEstimate) error {
	if err := writeScanResult(cmd, scanReport, outputPath, jsonOutput); err != nil {
		return err
	}
	if status != "paused" || jsonOutput || resumableTasks <= 0 {
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Audit paused with %d resumable task(s) saved. Resume this audit with: penta resume %s --scope SCOPE.yaml --ack-authorized (optional --run-budget 90m to 180m)\n", resumableTasks, security.EscapeTerminalControls(scanReport.ID))
	if err != nil {
		return err
	}
	if estimate == nil {
		return nil
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n", continuationEstimateNotice(*estimate))
	return err
}

func continuationEstimateNotice(estimate scanner.PlanWorkEstimate) string {
	if estimate.UnbudgetedTasks > 0 {
		return fmt.Sprintf("Known queued task-time envelope: %s across configured task timeouts; %d task(s) have no positive task budget. Adapter request volume and future blackbox-full work are unknown; this is not a wall-clock forecast.", estimate.TaskTimeoutEnvelope, estimate.UnbudgetedTasks)
	}
	return fmt.Sprintf("Known queued task-time envelope: %s across configured task timeouts. Adapter request volume and future blackbox-full work are unknown; this is not a wall-clock forecast.", estimate.TaskTimeoutEnvelope)
}

func writeScanResult(cmd *cobra.Command, scanReport report.Report, outputPath string, jsonOutput bool) error {
	if outputPath != "" {
		written, err := writeAuditReport(outputPath, scanReport)
		if err != nil {
			return err
		}
		outputPath = written
	}
	if jsonOutput {
		return report.WriteJSON(cmd.OutOrStdout(), scanReport)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "SCAN_ID: %s\nTasks: %d\nFindings: %d\n", security.EscapeTerminalControls(scanReport.ID), len(scanReport.ModuleExecutions), len(scanReport.Findings)); err != nil {
		return err
	}
	for _, warning := range scanReport.Warnings {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Warning: %s\n", security.EscapeTerminalControls(security.Redact(warning))); err != nil {
			return err
		}
	}
	for _, execution := range scanReport.ModuleExecutions {
		if execution.Status == report.ExecutionCompleted {
			continue
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s", security.EscapeTerminalControls(execution.ModuleID), security.EscapeTerminalControls(string(execution.Status))); err != nil {
			return err
		}
		if execution.Reason != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), " — %s", security.EscapeTerminalControls(security.Redact(execution.Reason))); err != nil {
				return err
			}
		}
		if execution.Failure != nil {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), " [%s; component=%s; retryable=%t]", security.EscapeTerminalControls(string(execution.Failure.Code)), security.EscapeTerminalControls(security.Redact(execution.Failure.Component)), execution.Failure.Retryable); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout()); err != nil {
			return err
		}
	}
	if outputPath != "" {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Report: %s\n", security.EscapeTerminalControls(outputPath))
		return err
	}
	return nil
}

func readScopeDocument(path string) (scope.Scope, string, error) {
	data, err := readBoundedFile(path, scope.MaxScopeDocumentSize)
	if err != nil {
		return scope.Scope{}, "", fmt.Errorf("read authorization scope: %w", err)
	}
	authorized, err := scope.Parse(strings.NewReader(string(data)))
	if err != nil {
		return scope.Scope{}, "", fmt.Errorf("parse authorization scope: %w", err)
	}
	normalized, err := yaml.Marshal(authorized)
	if err != nil {
		return scope.Scope{}, "", fmt.Errorf("encode normalized authorization scope: %w", err)
	}
	return authorized, security.Redact(string(normalized)), nil
}

func parsePortSelection(values []string) ([]int, error) {
	ports := make([]int, 0)
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if startText, endText, found := strings.Cut(item, "-"); found {
				start, startErr := strconv.Atoi(startText)
				end, endErr := strconv.Atoi(endText)
				if startErr != nil || endErr != nil || start < 1 || end > 65535 || start > end || end-start > 4095 {
					return nil, fmt.Errorf("invalid port range %q; ranges may contain at most 4096 ports", item)
				}
				for port := start; port <= end; port++ {
					ports = append(ports, port)
				}
				continue
			}
			port, err := strconv.Atoi(item)
			if err != nil || port < 1 || port > 65535 {
				return nil, fmt.Errorf("invalid port %q; use a value between 1 and 65535", item)
			}
			ports = append(ports, port)
		}
	}
	if len(ports) > 4096 {
		return nil, fmt.Errorf("port selection exceeds 4096 ports")
	}
	return ports, nil
}

func applyRequestedTimeout(plan *scanner.Plan, requested time.Duration) {
	if requested <= 0 {
		return
	}
	if plan.TaskTimeoutOverride <= 0 || requested < plan.TaskTimeoutOverride {
		plan.TaskTimeoutOverride = requested
	}
	for i := range plan.Tasks {
		if plan.Tasks[i].Timeout <= 0 || requested < plan.Tasks[i].Timeout {
			plan.Tasks[i].Timeout = requested
		}
		syncTaskCheckBudgets(&plan.Tasks[i])
	}
}

func syncTaskCheckBudgets(task *scanner.Task) {
	if task == nil {
		return
	}
	budget := task.Timeout.Milliseconds()
	if budget < 0 {
		budget = 0
	}
	for index := range task.Checks {
		task.Checks[index].ConfiguredBudgetMS = budget
	}
}

func applyRequestedLimits(plan *scanner.Plan, threads, rate int) {
	if threads > 0 {
		plan.MaxConcurrency = minPositive(plan.MaxConcurrency, threads)
	}
	if rate > 0 {
		plan.MaxRate = minPositive(plan.MaxRate, rate)
	}
	for i := range plan.Tasks {
		plan.Tasks[i].Concurrency = minPositive(plan.Tasks[i].Concurrency, plan.MaxConcurrency)
		plan.Tasks[i].Rate = minPositive(plan.Tasks[i].Rate, plan.MaxRate)
	}
}

func scopeTaskIDs(plan scanner.Plan, scanID string) scanner.Plan {
	ids := make(map[string]string, len(plan.Tasks))
	for _, task := range plan.Tasks {
		ids[task.ID] = scanID + "-" + task.ID
	}
	for i := range plan.Tasks {
		plan.Tasks[i].ID = ids[plan.Tasks[i].ID]
		for j := range plan.Tasks[i].Dependencies {
			if scoped, ok := ids[plan.Tasks[i].Dependencies[j]]; ok {
				plan.Tasks[i].Dependencies[j] = scoped
			}
		}
	}
	return plan
}

func targetLabels(targets []target.Target) []string {
	labels := make([]string, 0, len(targets))
	for _, endpoint := range targets {
		label := endpoint.Host
		if endpoint.Port != 0 {
			label = netJoinHostPort(endpoint.Host, endpoint.Port)
		} else if endpoint.Scheme != "" {
			label = endpoint.Host
		}
		if endpoint.Scheme != "" {
			label = endpoint.Scheme + "://" + label
		}
		labels = append(labels, label)
	}
	return labels
}

func legacyTargetLabels(targets []target.Target) []string {
	labels := make([]string, 0, len(targets))
	for _, endpoint := range targets {
		label := endpoint.Host
		if endpoint.Port != 0 {
			label = netJoinHostPort(endpoint.Host, endpoint.Port)
		} else if endpoint.Scheme != "" {
			label = endpoint.Scheme + "://" + endpoint.Host
		}
		labels = append(labels, label)
	}
	return labels
}

func preserveStoredTaskIDs(plan, stored scanner.Plan) (scanner.Plan, error) {
	storedByKey := make(map[string]string, len(stored.Tasks))
	for _, task := range stored.Tasks {
		key := taskKey(task)
		if _, exists := storedByKey[key]; exists {
			return scanner.Plan{}, fmt.Errorf("saved plan contains duplicate task identity")
		}
		storedByKey[key] = task.ID
	}
	replacements := make(map[string]string, len(plan.Tasks))
	for index := range plan.Tasks {
		newID := plan.Tasks[index].ID
		if storedID, ok := storedByKey[taskKey(plan.Tasks[index])]; ok {
			plan.Tasks[index].ID = storedID
			replacements[newID] = storedID
		}
	}
	for index := range plan.Tasks {
		for dependencyIndex, dependencyID := range plan.Tasks[index].Dependencies {
			if storedID, ok := replacements[dependencyID]; ok {
				plan.Tasks[index].Dependencies[dependencyIndex] = storedID
			}
		}
	}
	return plan, nil
}

func netJoinHostPort(host string, port int) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s:%d", host, port)
}

func taskKey(task scanner.Task) string {
	parts := []string{task.ModuleID, string(task.Target.Kind), task.Target.Host, task.Target.Scheme, strconv.Itoa(task.Target.Port), strconv.Itoa(task.Port)}
	if task.ModuleID == "web-parameter-validation" {
		// GET and POST marker validations can share an origin but are separate
		// checkpoint units with different request classes and completion states.
		parts = append(parts, task.ID)
	}
	return strings.Join(parts, "|")
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func cloneTasks(tasks []scanner.Task) []scanner.Task {
	cloned := make([]scanner.Task, len(tasks))
	copy(cloned, tasks)
	for index := range cloned {
		cloned[index].Dependencies = append([]string(nil), tasks[index].Dependencies...)
		cloned[index].DKIMSelectors = append([]string(nil), tasks[index].DKIMSelectors...)
	}
	return cloned
}

func newScanID(dependencies scanDependencies) (string, error) {
	if dependencies.NewScanID != nil {
		return dependencies.NewScanID()
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate scan ID: %w", err)
	}
	return fmt.Sprintf("scan-%d-%s", time.Now().UTC().Unix(), hex.EncodeToString(random[:])), nil
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

func stableReportID(parts ...string) string {
	return "penta-" + shortHash(strings.Join(parts, "\x00"))
}

func moduleToolID(moduleID string) string {
	switch moduleID {
	case "dns-inventory":
		return "dnsx"
	case "passive-subdomain-discovery":
		return "subfinder"
	case "http-analysis":
		return "httpx"
	case "web-template-audit":
		return "nuclei"
	case "network-service-audit":
		return "nmap"
	default:
		return ""
	}
}

func scanStatus(ctx context.Context, results map[string]scanner.TaskResult) string {
	if ctx != nil && ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "paused"
		}
		return "cancelled"
	}
	partial := false
	for _, result := range results {
		if result.Status == report.ExecutionCancelled {
			return "cancelled"
		}
		if result.Status != report.ExecutionCompleted {
			partial = true
		}
	}
	if partial {
		return "partial"
	}
	return "completed"
}

func minPositive(values ...int) int {
	minimum := 0
	for _, value := range values {
		if value > 0 && (minimum == 0 || value < minimum) {
			minimum = value
		}
	}
	return minimum
}
