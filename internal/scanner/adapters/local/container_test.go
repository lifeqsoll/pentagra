package local

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"penta/internal/audit"
	"penta/internal/report"
	"penta/internal/scanner"
)

func TestContainerAdapterReportsEvidenceBackedConfigurationRisks(t *testing.T) {
	commands := containerAuditCommands{
		lists: map[string][]byte{
			"docker": []byte("{\"ID\":\"abcdef012345\",\"Names\":\"api\",\"Image\":\"example/api:1\",\"State\":\"running\",\"Ports\":\"0.0.0.0:8443->443/tcp\"}\n"),
		},
		inspects: map[string][]byte{
			"abcdef012345": []byte(`[{"Id":"abcdef012345","Config":{"User":"root","Env":["API_TOKEN=container-secret"]},"HostConfig":{"Privileged":true,"PidMode":"host","NetworkMode":"host","ReadonlyRootfs":false,"CapAdd":["SYS_ADMIN"],"SecurityOpt":["seccomp=unconfined"]},"Mounts":[{"Type":"bind","Source":"/run/docker.sock","Destination":"/var/run/docker.sock","RW":true}]}]`),
		},
		failures: map[string]error{"podman": &exec.Error{Name: "podman", Err: exec.ErrNotFound}},
	}
	collector := audit.LinuxCollector{GOOS: "linux", Commands: commands}
	result := (Adapter{Collector: collector}).Run(context.Background(), localTask("container-inventory"))
	if result.Status != report.ExecutionPartial || result.Reason == "" {
		t.Fatalf("container result status/reason = %s / %q; want partial with explicit source degradation", result.Status, result.Reason)
	}
	if len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, "containers/docker") || !strings.Contains(result.Evidence[0].Content, "containers/podman") {
		t.Fatalf("container evidence did not preserve per-runtime outcomes: %#v", result.Evidence)
	}
	var containerID string
	for _, asset := range result.Assets {
		if asset.Type == "container" && asset.Name == "api" {
			containerID = asset.ID
			if len(asset.EvidenceIDs) != 1 || asset.Source == "" || asset.Confidence < 0.9 {
				t.Errorf("container asset lacks provenance: %#v", asset)
			}
		}
	}
	if containerID == "" {
		t.Fatalf("container asset missing: %#v", result.Assets)
	}
	foundRunRelation := false
	for _, relation := range result.Relations {
		if relation.ToID == containerID && relation.Type == report.RelationRuns {
			foundRunRelation = true
			if len(relation.EvidenceIDs) != 1 || relation.Confidence < 0.9 {
				t.Errorf("container RUNS relation lacks provenance: %#v", relation)
			}
		}
	}
	if !foundRunRelation {
		t.Fatalf("host-to-container RUNS relation missing: %#v", result.Relations)
	}
	wantTitles := []string{
		"privileged mode", "host pid namespace", "host network namespace", "root user",
		"dangerous capability", "unconfined security profile", "runtime socket", "all network interfaces",
	}
	for _, title := range wantTitles {
		found := false
		for _, finding := range result.Findings {
			if strings.Contains(strings.ToLower(finding.Title), title) {
				found = true
				if finding.Asset != containerID || finding.EvidenceID != result.Evidence[0].ID || len(finding.EvidenceIDs) != 1 {
					t.Errorf("finding %q is not linked to its container evidence: %#v", finding.Title, finding)
				}
				if finding.CVE != "" || finding.CVSS != nil || finding.SourceTool == "" || finding.Confidence <= 0 || finding.Remediation == "" {
					t.Errorf("finding %q contains fabricated vulnerability data or lacks context: %#v", finding.Title, finding)
				}
			}
		}
		if !found {
			t.Errorf("confirmed risk %q has no finding: %#v", title, result.Findings)
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"container-secret", "/run/docker.sock", "Source\":\"/run", "Destination"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Errorf("container report exposed %q: %s", forbidden, encoded)
		}
	}
}

func TestContainerAdapterDoesNotCreateFindingsFromUninspectedContainer(t *testing.T) {
	for name, output := range map[string][]byte{
		"malformed":     []byte("not-json"),
		"mismatched-id": []byte(`[{"Id":"123456abcdef","Config":{"User":"root"},"HostConfig":{"Privileged":true}}]`),
	} {
		t.Run(name, func(t *testing.T) {
			commands := containerAuditCommands{
				lists:    map[string][]byte{"docker": []byte("{\"ID\":\"abcdef999999\",\"Names\":\"unknown\",\"Image\":\"example/unknown:1\",\"State\":\"running\"}\n")},
				inspects: map[string][]byte{"abcdef999999": output},
				failures: map[string]error{"podman": errors.New("missing optional runtime")},
			}
			result := (Adapter{Collector: audit.LinuxCollector{GOOS: "linux", Commands: commands}}).Run(context.Background(), localTask("container-inventory"))
			if result.Status != report.ExecutionPartial || len(result.Findings) != 0 {
				t.Fatalf("uninspected container status/findings = %s/%#v; want partial without invented findings", result.Status, result.Findings)
			}
			if !strings.Contains(result.Reason, "source") {
				t.Fatalf("uninspected runtime reason = %q, want transparent partial status", result.Reason)
			}
		})
	}
}

type containerAuditCommands struct {
	lists    map[string][]byte
	inspects map[string][]byte
	failures map[string]error
}

func (commands containerAuditCommands) Run(ctx context.Context, name string, args []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := commands.failures[name]; err != nil {
		return nil, err
	}
	for index, arg := range args {
		if arg == "ps" {
			return commands.lists[name], nil
		}
		if arg == "inspect" && index+1 < len(args) {
			return commands.inspects[args[index+1]], nil
		}
	}
	return nil, errors.New("unexpected container command")
}

var _ scanner.Adapter = Adapter{}
