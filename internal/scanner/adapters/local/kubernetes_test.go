package local

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"penta/internal/audit"
	"penta/internal/report"
)

func TestKubernetesAdapterBuildsEvidenceBackedAssetsFindingsAndRelations(t *testing.T) {
	manifest := `apiVersion: v1
kind: Pod
metadata:
  name: risky-api
  namespace: payments
spec:
  hostPID: true
  containers:
    - name: api
      securityContext:
        privileged: true
        runAsUser: 0
        allowPrivilegeEscalation: true
      ports:
        - containerPort: 8080
          hostPort: 8080
      volumeMounts:
        - name: runtime
          mountPath: /var/run/docker.sock
  volumes:
    - name: runtime
      hostPath:
        path: /var/run/docker.sock
        type: Socket
`
	collector := audit.LinuxCollector{
		GOOS: "linux",
		FS:   fstest.MapFS{"etc/kubernetes/manifests/pod.yaml": &fstest.MapFile{Data: []byte(manifest)}},
	}
	result := (Adapter{Collector: collector}).Run(context.Background(), localTask("kubernetes-inventory"))
	if result.Status != report.ExecutionCompleted || len(result.Evidence) != 1 {
		t.Fatalf("Kubernetes result status/evidence = %s/%#v: %s", result.Status, result.Evidence, result.Reason)
	}
	var workloadID, containerID string
	for _, asset := range result.Assets {
		if asset.Type == "kubernetes_workload" && asset.Name == "payments/risky-api" {
			workloadID = asset.ID
		}
		if asset.Type == "kubernetes_container" && asset.Name == "api" {
			containerID = asset.ID
		}
		if strings.HasPrefix(asset.Type, "kubernetes_") && (asset.Source == "" || asset.Confidence <= 0 || len(asset.EvidenceIDs) != 1) {
			t.Errorf("Kubernetes asset lacks source/confidence/evidence: %#v", asset)
		}
	}
	if workloadID == "" || containerID == "" {
		t.Fatalf("Kubernetes graph assets missing: %#v", result.Assets)
	}
	if len(result.Findings) < 4 {
		t.Fatalf("confirmed Kubernetes risks produced only %d findings: %#v", len(result.Findings), result.Findings)
	}
	for _, finding := range result.Findings {
		if (finding.Asset != containerID && finding.Asset != workloadID) || finding.EvidenceID != result.Evidence[0].ID || len(finding.EvidenceIDs) != 1 || finding.SourceTool == "" || finding.Confidence <= 0 || finding.Remediation == "" {
			t.Errorf("Kubernetes finding lacks asset/provenance/evidence/remediation: %#v", finding)
		}
		if finding.CVE != "" || finding.CVSS != nil {
			t.Errorf("Kubernetes finding invented CVE/CVSS: %#v", finding)
		}
	}
	hostToWorkload, workloadToContainer := false, false
	for _, relation := range result.Relations {
		if relation.ToID == workloadID && relation.Type == report.RelationRuns {
			hostToWorkload = true
		}
		if relation.FromID == workloadID && relation.ToID == containerID && relation.Type == report.RelationRuns {
			workloadToContainer = true
		}
	}
	if !hostToWorkload || !workloadToContainer {
		t.Fatalf("Kubernetes workload/container RUNS graph links missing: %#v", result.Relations)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"/var/run/docker.sock", "kind: Pod", "volumeMounts"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Errorf("Kubernetes report leaked raw manifest detail %q: %s", forbidden, encoded)
		}
	}
}
