package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

func TestKubernetesInventoryReadsLocalManifestsAndKeepsOnlySafeFacts(t *testing.T) {
	var calls []string
	manifest := `apiVersion: v1
kind: Pod
metadata:
  name: risky-api
  namespace: payments
  annotations:
    access-token: do-not-persist-this
spec:
  hostPID: true
  hostNetwork: true
  containers:
    - name: api
      image: example/api:1
      env:
        - name: API_TOKEN
          value: fixture-secret
      securityContext:
        privileged: true
        runAsUser: 0
        allowPrivilegeEscalation: true
        readOnlyRootFilesystem: false
        capabilities:
          add: [SYS_ADMIN]
      ports:
        - containerPort: 8443
          hostPort: 9443
      volumeMounts:
        - name: runtime
          mountPath: /var/run/docker.sock
  volumes:
    - name: runtime
      hostPath:
        path: /var/run/docker.sock
        type: Socket
`
	collector := LinuxCollector{
		GOOS: "linux",
		FS: fstest.MapFS{
			"etc/kubernetes/manifests/risky.yaml": &fstest.MapFile{Data: []byte(manifest)},
		},
		Commands: recordingLocalCommands{calls: &calls},
	}
	snapshot, err := collector.CollectModule(context.Background(), "kubernetes-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	status, ok := localStatus(snapshot.Sources, "orchestration/kubernetes-manifests")
	if !ok || status.Status != "completed" {
		t.Fatalf("Kubernetes manifest source = %#v (exists=%v), want completed", status, ok)
	}
	if snapshot.Kubernetes != true {
		t.Fatal("Kubernetes presence was not recorded")
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, expected := range []string{"risky-api", "payments", "privileged", "host_pid", "host_network", "SYS_ADMIN", "host_port", "runtime_socket", "sensitive_path"} {
		if !strings.Contains(text, expected) {
			t.Errorf("safe Kubernetes fact %q missing from %s", expected, text)
		}
	}
	for _, forbidden := range []string{"fixture-secret", "do-not-persist-this", "/var/run/docker.sock", "apiVersion", "volumeMounts"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("Kubernetes inventory retained %q: %s", forbidden, text)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("local Kubernetes inventory invoked external commands: %v", calls)
	}
}

func TestKubernetesInventoryDoesNotInferRuntimeSocketFromFilename(t *testing.T) {
	manifest := `apiVersion: v1
kind: Pod
metadata:
  name: file-mount
spec:
  containers:
    - name: api
      volumeMounts:
        - name: misleading
          mountPath: /tmp/docker.sock
  volumes:
    - name: misleading
      hostPath:
        path: /tmp/docker.sock
        type: File
`
	snapshot, err := (LinuxCollector{GOOS: "linux", FS: fstest.MapFS{
		"etc/kubernetes/manifests/file.yaml": &fstest.MapFile{Data: []byte(manifest)},
	}}).CollectModule(context.Background(), "kubernetes-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	if len(snapshot.KubernetesWorkloads) != 1 || len(snapshot.KubernetesWorkloads[0].Containers) != 1 {
		t.Fatalf("workload/container not collected: %#v", snapshot.KubernetesWorkloads)
	}
	mounts := snapshot.KubernetesWorkloads[0].Containers[0].Mounts
	if len(mounts) != 1 {
		t.Fatalf("mounts = %#v, want one hostPath mount", mounts)
	}
	if mounts[0].RuntimeSocket {
		t.Fatalf("regular hostPath file classified as runtime socket: %#v", mounts[0])
	}
}

func TestKubernetesInventoryReportsPartialForMalformedAndOversizedFiles(t *testing.T) {
	tooLarge := strings.Repeat("# comment\n", 20000)
	source := fstest.MapFS{
		"etc/kubernetes/manifests/broken.yaml": &fstest.MapFile{Data: []byte("kind: [unterminated")},
		"etc/kubernetes/manifests/large.yaml":  &fstest.MapFile{Data: []byte(tooLarge)},
	}
	snapshot, err := (LinuxCollector{GOOS: "linux", FS: source}).CollectModule(context.Background(), "kubernetes-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	status, ok := localStatus(snapshot.Sources, "orchestration/kubernetes-manifests")
	if !ok || status.Status != "partial" || status.Reason == "" {
		t.Fatalf("Kubernetes source status = %#v (exists=%v), want explicit partial result", status, ok)
	}
	if got := kubernetesWorkloadCount(t, snapshot); got != 0 {
		t.Fatalf("malformed manifests produced %d workloads", got)
	}
}

func TestKubernetesInventoryRejectsYAMLAliasesAndSkipsSymlinkFiles(t *testing.T) {
	alias := `apiVersion: v1
kind: Pod
metadata: &meta
  name: aliased
spec:
  hostPID: true
metadataCopy: *meta
`
	source := fstest.MapFS{
		"etc/kubernetes/manifests/alias.yaml": &fstest.MapFile{Data: []byte(alias)},
		"etc/kubernetes/manifests/link.yaml":  &fstest.MapFile{Data: []byte("../private.yaml"), Mode: fs.ModeSymlink},
	}
	snapshot, err := (LinuxCollector{GOOS: "linux", FS: source}).CollectModule(context.Background(), "kubernetes-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	status, ok := localStatus(snapshot.Sources, "orchestration/kubernetes-manifests")
	if !ok || status.Status != "partial" {
		t.Fatalf("unsafe manifest source status = %#v (exists=%v), want partial", status, ok)
	}
	if got := kubernetesWorkloadCount(t, snapshot); got != 0 {
		t.Fatalf("unsafe manifests produced %d workloads", got)
	}
}

func TestKubernetesInventoryMarksDuplicateKeysAndWrongFieldTypesPartial(t *testing.T) {
	manifest := `apiVersion: v1
kind: Pod
metadata:
  name: ambiguous
spec:
  hostPID: false
  hostPID: true
  containers:
    - name: api
      ports:
        - containerPort: 443
          hostPort: not-a-port
`
	snapshot, err := (LinuxCollector{GOOS: "linux", FS: fstest.MapFS{
		"etc/kubernetes/manifests/ambiguous.yaml": &fstest.MapFile{Data: []byte(manifest)},
	}}).CollectModule(context.Background(), "kubernetes-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	status, ok := localStatus(snapshot.Sources, "orchestration/kubernetes-manifests")
	if !ok || status.Status != "partial" || status.Reason == "" {
		t.Fatalf("ambiguous manifest status = %#v (exists=%v), want explicit partial", status, ok)
	}
}

func TestKubernetesInventoryMissingManifestDirectoryDegradesOnlyItsSource(t *testing.T) {
	snapshot, err := (LinuxCollector{GOOS: "linux", FS: fstest.MapFS{"etc/os-release": &fstest.MapFile{Data: []byte("ID=fixture")}}}).CollectModule(context.Background(), "kubernetes-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	status, ok := localStatus(snapshot.Sources, "orchestration/kubernetes-manifests")
	if !ok || status.Status != "skipped" || status.Reason == "" {
		t.Fatalf("missing manifest directory status = %#v (exists=%v), want explicit skip", status, ok)
	}
	if got := kubernetesWorkloadCount(t, snapshot); got != 0 {
		t.Fatalf("missing manifest directory produced %d workloads", got)
	}
}

func TestKubernetesInventoryEnforcesManifestCountLimit(t *testing.T) {
	files := fstest.MapFS{}
	const expectedManifestLimit = 64
	for index := 0; index <= expectedManifestLimit; index++ {
		name := fmt.Sprintf("etc/kubernetes/manifests/pod-%03d.yaml", index)
		files[name] = &fstest.MapFile{Data: []byte(fmt.Sprintf("kind: Pod\nmetadata: {name: pod-%d}\nspec: {containers: []}\n", index))}
	}
	snapshot, err := (LinuxCollector{GOOS: "linux", FS: files}).CollectModule(context.Background(), "kubernetes-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	status, ok := localStatus(snapshot.Sources, "orchestration/kubernetes-manifests")
	if !ok || status.Status != "partial" {
		t.Fatalf("manifest count status = %#v (exists=%v), want partial at configured limit", status, ok)
	}
	if got := kubernetesWorkloadCount(t, snapshot); got != expectedManifestLimit {
		t.Fatalf("workload count = %d, want bounded limit %d", got, expectedManifestLimit)
	}
}

func kubernetesWorkloadCount(t *testing.T, snapshot LocalSnapshot) int {
	t.Helper()
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Workloads []json.RawMessage `json:"kubernetes_workloads"`
	}
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	return len(result.Workloads)
}
