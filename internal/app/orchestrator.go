package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"penta/internal/audit"
	"penta/internal/modules"
	"penta/internal/report"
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
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/storage"
	"penta/internal/target"
	builtinmodules "penta/modules"
)

const maxScanTargetFile = 1 << 20

type scanDependencies struct {
	Adapters                func(workspace string) (map[string]scanner.Adapter, error)
	OpenStore               func(path string) (*storage.Store, error)
	NewScanID               func() (string, error)
	PostgresStartupUser     string
	PostgresStartupDatabase string
	PostgresCredentials     *audit.PostgresCredentials
}

func newScanCommandWithDependencies(dependencies scanDependencies) *cobra.Command {
	var targetInputs []string
	var targetFile, profileID, scopeFile, outputPath string
	var modulesToRun, excludedModules, portInputs []string
	var dkimSelectors []string
	var axfrZone string
	var preset string
	pgUser, pgDatabase, pgPasswordEnv := os.Getenv("PGUSER"), os.Getenv("PGDATABASE"), "PGPASSWORD"
	var threads, rate int
	var timeout time.Duration
	var dryRun, localMode, ackAuthorized, jsonOutput bool
	command := &cobra.Command{
		Use:   "scan",
		Short: "Run an authorized profile through the planner and adapters",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(profileID) == "" {
				return errors.New("scan requires --profile")
			}
			if profileID == "postgresql" {
				configured, err := configurePostgresRuntime(dependencies, pgUser, pgDatabase, pgPasswordEnv, !dryRun, os.Getenv)
				if err != nil {
					return err
				}
				dependencies = configured
			}
			return runOrchestratedScan(cmd, dependencies, profileID, localMode, targetInputs, targetFile, modulesToRun, excludedModules, portInputs, preset, threads, rate, timeout, dryRun, scopeFile, ackAuthorized, jsonOutput, outputPath, dkimSelectors, axfrZone)
		},
	}
	command.Flags().StringVarP(&profileID, "profile", "p", "", "Profile from the built-in catalog")
	command.Flags().StringArrayVarP(&targetInputs, "target", "t", nil, "Target: domain, IP address, CIDR, or URL; repeat to add targets")
	command.Flags().StringVar(&targetFile, "target-file", "", "Read one target per line from a file")
	command.Flags().StringVarP(&scopeFile, "scope", "s", "", "Path to the YAML authorization scope file")
	command.Flags().StringArrayVar(&modulesToRun, "modules", nil, "Module to include; repeat to add modules")
	command.Flags().StringArrayVar(&excludedModules, "exclude", nil, "Module to exclude; repeat to add modules")
	command.Flags().StringVar(&preset, "preset", "", "Execution preset: passive, standard, or deep")
	command.Flags().IntVar(&threads, "threads", 0, "Maximum task concurrency; cannot exceed the scope limit")
	command.Flags().IntVar(&rate, "rate", 0, "Maximum request rate; cannot exceed the scope limit")
	command.Flags().DurationVar(&timeout, "timeout", 0, "Maximum task timeout; cannot exceed the module limit")
	command.Flags().StringArrayVar(&portInputs, "ports", nil, "TCP ports or ranges, for example 80,443,8000-8010")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "Validate and print the plan without running adapters or creating a scan record")
	command.Flags().BoolVar(&localMode, "local", false, "Run a local read-only profile against the local host")
	command.Flags().BoolVar(&ackAuthorized, "ack-authorized", false, "Confirm authorization for every listed target")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	command.Flags().StringVar(&outputPath, "output", "", "Atomically save a JSON report inside the workspace")
	command.Flags().StringArrayVar(&dkimSelectors, "dkim-selector", nil, "Explicit DKIM selector to query; may be repeated, selector discovery is not performed")
	command.Flags().StringVar(&axfrZone, "axfr-zone", "", "One explicitly authorized DNS zone for the opt-in dns-zone-transfer module")
	command.Flags().StringVar(&pgUser, "pg-user", pgUser, "Explicit PostgreSQL role for startup metadata and the read-only audit; defaults to PGUSER")
	command.Flags().StringVar(&pgDatabase, "pg-database", pgDatabase, "Explicit PostgreSQL database for startup metadata and the read-only audit; defaults to PGDATABASE")
	command.Flags().StringVar(&pgPasswordEnv, "pg-password-env", pgPasswordEnv, "Environment variable containing the PostgreSQL password; its value is never persisted")
	return command
}

func runOrchestratedScan(cmd *cobra.Command, dependencies scanDependencies, profileID string, localMode bool, targetInputs []string, targetFile string, include, exclude, portInputs []string, preset string, threads, rate int, timeout time.Duration, dryRun bool, scopeFile string, ackAuthorized, jsonOutput bool, outputPath string, dkimSelectors []string, axfrZone string) error {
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
	plan, err := scanner.BuildPlanWithPorts(profileID, include, exclude, preset, parsedTargets, currentScope, registry, portSelection)
	if err != nil {
		return fmt.Errorf("build scan plan: %w", err)
	}
	if err := applyDNSOptions(&plan, dkimSelectors, axfrZone); err != nil {
		return err
	}
	applyRequestedTimeout(&plan, timeout)
	applyRequestedLimits(&plan, threads, rate)
	if dryRun {
		return writeJSON(cmd.OutOrStdout(), plan)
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
	plan = scopeTaskIDs(plan, scanID)
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("encode scan plan: %w", err)
	}
	modulesJSON := uniqueStrings(include)
	engagementName := security.Redact(currentScope.Engagement.Name)
	engagementID := "eng-" + shortHash(strings.ToLower(engagementName))
	record := storage.ScanRecord{
		ID: scanID, EngagementID: engagementID, EngagementName: engagementName,
		ProfileID: profileID, Preset: plan.Preset, Status: "running", ScopeYAML: safeScopeYAML,
		Targets: targetLabels(plan.Targets), Modules: modulesJSON, PlanJSON: planJSON, StartedAt: time.Now().UTC(),
	}
	if err := store.CreateScan(cmd.Context(), record); err != nil {
		return fmt.Errorf("create scan %s record: %w", scanID, err)
	}
	results := make(map[string]scanner.TaskResult)
	persistErr := scheduleAndPersist(cmd.Context(), store, scanID, engagementID, plan, adapters, scanner.SchedulerLimits{Concurrency: threads, Rate: rate}, results)
	status := scanStatus(cmd.Context(), results)
	finalReport := buildScanReport(scanID, profileID, plan, results)
	if persistErr == nil {
		persistErr = store.PersistScanReport(context.WithoutCancel(cmd.Context()), scanID, engagementID, finalReport)
	}
	summary, _ := json.Marshal(scanSummary{Status: status, TaskCount: len(plan.Tasks), ResultCount: len(results)})
	if err := store.UpdateScanStatus(context.WithoutCancel(cmd.Context()), scanID, status, time.Now().UTC(), summary); persistErr == nil && err != nil {
		persistErr = err
	}
	if persistErr != nil {
		return fmt.Errorf("scan %s: persist progress: %w", scanID, persistErr)
	}
	return writeScanResult(cmd, finalReport, outputPath, jsonOutput)
}

func supportsLocalPlannerProfile(profileID string) bool {
	switch profileID {
	case "linux-vps", "internal-network", "vpn", "proxy-infrastructure", "proxy-vpn":
		return true
	default:
		return false
	}
}

func newResumeCommand() *cobra.Command {
	return newResumeCommandWithDependencies(scanDependencies{})
}

func newResumeCommandWithDependencies(dependencies scanDependencies) *cobra.Command {
	var scopeFile, outputPath string
	pgUser, pgDatabase, pgPasswordEnv := os.Getenv("PGUSER"), os.Getenv("PGDATABASE"), "PGPASSWORD"
	var threads, rate int
	var timeout time.Duration
	var ackAuthorized, jsonOutput bool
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
			configured, err := configurePostgresRuntime(dependencies, pgUser, pgDatabase, pgPasswordEnv, true, os.Getenv)
			if err != nil {
				return err
			}
			dependencies = configured
			return resumeScan(cmd, dependencies, args[0], scopeFile, threads, rate, timeout, jsonOutput, outputPath)
		},
	}
	command.Flags().StringVarP(&scopeFile, "scope", "s", "", "Path to the current YAML authorization scope file")
	command.Flags().BoolVar(&ackAuthorized, "ack-authorized", false, "Confirm current authorization for the saved targets")
	command.Flags().IntVar(&threads, "threads", 0, "Maximum concurrency; cannot exceed either scope limit")
	command.Flags().IntVar(&rate, "rate", 0, "Maximum request rate; cannot exceed either scope limit")
	command.Flags().DurationVar(&timeout, "timeout", 0, "Task timeout; cannot exceed the saved limit")
	command.Flags().StringVar(&pgUser, "pg-user", pgUser, "Explicit PostgreSQL role for passwordless startup metadata and the read-only audit")
	command.Flags().StringVar(&pgDatabase, "pg-database", pgDatabase, "Explicit PostgreSQL database for startup metadata and the read-only audit")
	command.Flags().StringVar(&pgPasswordEnv, "pg-password-env", pgPasswordEnv, "Environment variable containing the PostgreSQL password; its value is never persisted")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	command.Flags().StringVar(&outputPath, "output", "", "Atomically save a JSON report inside the workspace")
	return command
}

func resumeScan(cmd *cobra.Command, dependencies scanDependencies, scanID, scopeFile string, threads, rate int, timeout time.Duration, jsonOutput bool, outputPath string) error {
	currentScope, _, err := readScopeDocument(scopeFile)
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
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		return fmt.Errorf("load module registry: %w", err)
	}
	requestedPorts := append([]int(nil), storedPlan.Ports...)
	basePlan, err := scanner.BuildPlanWithPorts(saved.ProfileID, storedPlan.IncludeModules, storedPlan.ExcludeModules, saved.Preset, storedPlan.Targets, savedScope, registry, requestedPorts)
	if err != nil {
		return fmt.Errorf("revalidate saved scan plan: %w", err)
	}
	currentPlan, err := scanner.BuildPlanWithPorts(saved.ProfileID, storedPlan.IncludeModules, storedPlan.ExcludeModules, saved.Preset, storedPlan.Targets, currentScope, registry, requestedPorts)
	if err != nil {
		return fmt.Errorf("revalidate current authorization: %w", err)
	}
	basePlan.MaxRate = minPositive(basePlan.MaxRate, currentPlan.MaxRate, storedPlan.MaxRate)
	basePlan.MaxConcurrency = minPositive(basePlan.MaxConcurrency, currentPlan.MaxConcurrency, storedPlan.MaxConcurrency)
	applyRequestedTimeout(&basePlan, timeout)
	storedByKey := make(map[string]scanner.Task, len(storedPlan.Tasks))
	for _, task := range storedPlan.Tasks {
		storedByKey[taskKey(task)] = task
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
			}
		}
		if current, ok := currentByKey[taskKey(basePlan.Tasks[i])]; ok {
			basePlan.Tasks[i].InitialStatus = current.InitialStatus
			basePlan.Tasks[i].InitialReason = current.InitialReason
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
	fullPlan := basePlan
	fullPlan.Tasks = cloneTasks(basePlan.Tasks)
	expectedTaskIDs := make(map[string]scanner.Task, len(basePlan.Tasks))
	for _, task := range basePlan.Tasks {
		expectedTaskIDs[task.ID] = task
	}
	storedTasks, err := store.GetScanTasks(cmd.Context(), scanID)
	if err != nil {
		return err
	}
	results := make(map[string]scanner.TaskResult, len(storedTasks))
	storedStatus := make(map[string]string, len(storedTasks))
	resultAvailable := make(map[string]bool, len(storedTasks))
	for _, task := range storedTasks {
		expected, ok := expectedTaskIDs[task.ID]
		if !ok || expected.ModuleID != task.ModuleID {
			return fmt.Errorf("saved task %q is not part of the validated scan plan", task.ID)
		}
		var taskResult scanner.TaskResult
		if len(task.ResultJSON) > 0 {
			if err := json.Unmarshal(task.ResultJSON, &taskResult); err != nil {
				return fmt.Errorf("saved task %q result is invalid: %w", task.ID, err)
			}
			if taskResult.TaskID != task.ID || taskResult.ModuleID != task.ModuleID || string(taskResult.Status) != task.Status {
				return fmt.Errorf("saved task %q result does not match its task record", task.ID)
			}
			results[task.ID] = taskResult
			resultAvailable[task.ID] = true
		}
		storedStatus[task.ID] = task.Status
	}
	completeIDs := make(map[string]bool)
	terminalIDs := make(map[string]bool)
	for taskID, status := range storedStatus {
		completeIDs[taskID] = status == string(report.ExecutionCompleted) && resultAvailable[taskID]
		terminalIDs[taskID] = completeIDs[taskID] || status == string(report.ExecutionDeniedScope) && resultAvailable[taskID]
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
	planJSON, err := json.Marshal(fullPlan)
	if err != nil {
		return fmt.Errorf("encode resumed scan plan: %w", err)
	}
	if err := store.UpdateScanPlan(cmd.Context(), scanID, planJSON); err != nil {
		return fmt.Errorf("save resumed scan plan: %w", err)
	}
	persistErr := scheduleAndPersist(cmd.Context(), store, scanID, saved.EngagementID, basePlan, adapters, scanner.SchedulerLimits{Concurrency: threads, Rate: rate}, results)
	status := scanStatus(cmd.Context(), results)
	if status == "completed" && len(basePlan.Tasks) == 0 {
		status = "completed"
	}
	finalReport := buildScanReport(scanID, saved.ProfileID, fullPlan, results)
	if persistErr == nil {
		persistErr = store.PersistScanReport(context.WithoutCancel(cmd.Context()), scanID, saved.EngagementID, finalReport)
	}
	summary, _ := json.Marshal(scanSummary{Status: status, TaskCount: len(storedPlan.Tasks), ResultCount: len(results)})
	if err := store.UpdateScanStatus(context.WithoutCancel(cmd.Context()), scanID, status, time.Now().UTC(), summary); persistErr == nil && err != nil {
		persistErr = err
	}
	if persistErr != nil {
		return fmt.Errorf("resume %s: persist progress: %w", scanID, persistErr)
	}
	return writeScanResult(cmd, finalReport, outputPath, jsonOutput)
}

type scanSummary struct {
	Status      string `json:"status"`
	TaskCount   int    `json:"task_count"`
	ResultCount int    `json:"result_count"`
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
		return dependencies.Adapters(root)
	}
	manager, err := defaultToolManagerFactory("")
	if err != nil {
		return nil, err
	}
	runner := &scanner.ProcessRunner{Tools: manager, Workspace: root}
	localCollector := audit.LinuxCollector{Commands: localadapter.ManagedCommandRunner{Runner: runner}}
	return map[string]scanner.Adapter{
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
	}, nil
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

func scheduleAndPersist(ctx context.Context, store *storage.Store, scanID, engagementID string, plan scanner.Plan, adapters map[string]scanner.Adapter, limits scanner.SchedulerLimits, results map[string]scanner.TaskResult) error {
	var mu sync.Mutex
	var firstErr error
	completed := 0
	progress := func(taskResult scanner.TaskResult) {
		mu.Lock()
		defer mu.Unlock()
		completed++
		results[taskResult.TaskID] = taskResult
		safeContext := context.WithoutCancel(ctx)
		encoded, err := json.Marshal(taskResult)
		if err == nil {
			err = store.UpsertTask(safeContext, scanID, storage.TaskRecord{
				ID: taskResult.TaskID, ModuleID: taskResult.ModuleID, Status: string(taskResult.Status),
				Target: taskResult.Target, Port: taskResult.Port, Reason: taskResult.Reason,
				ResultJSON: encoded, StartedAt: taskResult.StartedAt, CompletedAt: taskResult.CompletedAt,
			})
		}
		if err == nil && shouldPersistProgressReport(completed, len(plan.Tasks)) {
			currentReport := buildScanReport(scanID, plan.ProfileID, plan, results)
			err = store.PersistScanReport(safeContext, scanID, engagementID, currentReport)
		}
		if err == nil {
			var summary []byte
			summary, err = json.Marshal(scanSummary{Status: "running", TaskCount: len(plan.Tasks), ResultCount: len(results)})
			if err == nil {
				err = store.UpdateScanStatus(safeContext, scanID, "running", time.Time{}, summary)
			}
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	_ = (scanner.Scheduler{}).Run(ctx, plan, adapters, limits, progress)
	return firstErr
}

func buildScanReport(scanID, profileID string, plan scanner.Plan, results map[string]scanner.TaskResult) report.Report {
	resultList := make([]scanner.TaskResult, 0, len(results))
	for _, result := range results {
		resultList = append(resultList, result)
	}
	sort.Slice(resultList, func(i, j int) bool { return resultList[i].TaskID < resultList[j].TaskID })
	result := report.Report{
		ID: scanID, Title: "PENTAGRA Audit Report", Summary: fmt.Sprintf("Orchestrated scan for profile %s", profileID),
		GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Engagement: profileID, Targets: targetLabels(plan.Targets), Exclusions: append([]string(nil), plan.ScopeExclusions...)},
		Methodology: []string{"Selected modules were executed through the PENTA Tool Manager with the saved authorization scope."},
	}
	assetIndex := make(map[string]int)
	evidenceSeen := make(map[string]bool)
	findingSeen := make(map[string]bool)
	relationSeen := make(map[string]bool)
	for _, task := range resultList {
		result.ModuleExecutions = append(result.ModuleExecutions, report.ModuleExecution{
			ID: task.TaskID, ModuleID: task.ModuleID, ToolID: moduleToolID(task.ModuleID), Status: task.Status,
			Reason: task.Reason, StartedAt: task.StartedAt, CompletedAt: task.CompletedAt, DurationMS: task.DurationMS,
		})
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
		for _, finding := range task.Findings {
			if finding.ID == "" {
				finding.ID = stableReportID("finding", finding.Title, finding.Asset, finding.Service, finding.SourceTool)
			}
			if !findingSeen[finding.ID] {
				findingSeen[finding.ID] = true
				result.Findings = append(result.Findings, finding)
			}
		}
		for _, relation := range task.Relations {
			if relation.ID == "" {
				relation.ID = stableReportID("relation", relation.FromID, relation.ToID, string(relation.Type), relation.Source)
			}
			if !relationSeen[relation.ID] {
				relationSeen[relation.ID] = true
				result.Relations = append(result.Relations, relation)
			}
		}
	}
	return result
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
	seen := make(map[string]bool, len(existing))
	for _, item := range existing {
		seen[item] = true
	}
	for _, item := range incoming {
		if item != "" && !seen[item] {
			seen[item] = true
			existing = append(existing, item)
		}
	}
	return existing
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
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "SCAN_ID: %s\nTasks: %d\nFindings: %d\n", scanReport.ID, len(scanReport.ModuleExecutions), len(scanReport.Findings)); err != nil {
		return err
	}
	for _, execution := range scanReport.ModuleExecutions {
		if execution.Status == report.ExecutionCompleted {
			continue
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s", execution.ModuleID, execution.Status); err != nil {
			return err
		}
		if execution.Reason != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), " — %s", security.Redact(execution.Reason)); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout()); err != nil {
			return err
		}
	}
	if outputPath != "" {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Report: %s\n", outputPath)
		return err
	}
	return nil
}

func readScopeDocument(path string) (scope.Scope, string, error) {
	data, err := readBoundedFile(path, 1<<20)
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
	for i := range plan.Tasks {
		if plan.Tasks[i].Timeout <= 0 || requested < plan.Tasks[i].Timeout {
			plan.Tasks[i].Timeout = requested
		}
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
	return strings.Join([]string{task.ModuleID, string(task.Target.Kind), task.Target.Host, task.Target.Scheme, strconv.Itoa(task.Target.Port), strconv.Itoa(task.Port)}, "|")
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
	if ctx.Err() != nil {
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
