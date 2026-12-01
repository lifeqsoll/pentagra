package audit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

const (
	kubernetesManifestDirectory = "etc/kubernetes/manifests"
	maxKubernetesManifestFiles  = 64
	maxKubernetesManifestBytes  = 128 << 10
	maxKubernetesManifestTotal  = 2 << 20
	maxKubernetesManifestDocs   = 16
	maxKubernetesManifestNodes  = 20000
	maxKubernetesWorkloads      = 256
	maxKubernetesContainers     = 128
)

type kubernetesHostVolume struct {
	hostPath  bool
	sensitive bool
	socket    bool
}

func collectKubernetesManifests(ctx context.Context, source fs.FS, snapshot *LocalSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	directoryInfo, err := localStatNoSymlinkPath(source, kubernetesManifestDirectory)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			localSourceStatus(snapshot, "orchestration/kubernetes-manifests", "skipped", "No local Kubernetes static manifest directory was found in the fixed path allowlist.")
		} else {
			localSourceStatus(snapshot, "orchestration/kubernetes-manifests", "failed", "The fixed Kubernetes manifest directory could not be read safely.")
		}
		return nil
	}
	if !directoryInfo.IsDir() {
		localSourceStatus(snapshot, "orchestration/kubernetes-manifests", "failed", "The fixed Kubernetes manifest path is not a regular directory.")
		return nil
	}
	snapshot.Kubernetes = true
	entries, err := fs.ReadDir(source, kubernetesManifestDirectory)
	if err != nil {
		localSourceStatus(snapshot, "orchestration/kubernetes-manifests", "failed", "The fixed Kubernetes manifest directory could not be listed.")
		return nil
	}
	partial := false
	manifestFiles, totalBytes := 0, 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if !strings.EqualFold(filepath.Ext(name), ".yaml") && !strings.EqualFold(filepath.Ext(name), ".yml") {
			continue
		}
		manifestFiles++
		if manifestFiles > maxKubernetesManifestFiles {
			partial = true
			break
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			partial = true
			continue
		}
		clean := filepath.ToSlash(filepath.Join(kubernetesManifestDirectory, name))
		info, statErr := localStatNoSymlinkPath(source, clean)
		if statErr != nil || !info.Mode().IsRegular() {
			partial = true
			continue
		}
		if totalBytes >= maxKubernetesManifestTotal {
			partial = true
			break
		}
		data, readErr := readBounded(source, clean, maxKubernetesManifestBytes)
		if readErr != nil {
			partial = true
			continue
		}
		if len(data)+totalBytes > maxKubernetesManifestTotal {
			partial = true
			break
		}
		totalBytes += len(data)
		workloads, valid := parseKubernetesManifest(data)
		if !valid {
			partial = true
		}
		for _, workload := range workloads {
			if len(snapshot.KubernetesWorkloads) >= maxKubernetesWorkloads {
				partial = true
				break
			}
			snapshot.KubernetesWorkloads = append(snapshot.KubernetesWorkloads, workload)
		}
		if len(snapshot.KubernetesWorkloads) >= maxKubernetesWorkloads {
			break
		}
	}
	if manifestFiles == 0 {
		localSourceStatus(snapshot, "orchestration/kubernetes-manifests", "skipped", "No YAML workload manifests were found in the fixed Kubernetes path.")
	} else if partial {
		localSourceStatus(snapshot, "orchestration/kubernetes-manifests", "partial", "One or more Kubernetes manifests were unsafe, unreadable, malformed, or beyond the collection limits.")
	} else {
		localSourceStatus(snapshot, "orchestration/kubernetes-manifests", "completed", "")
	}
	sort.Slice(snapshot.KubernetesWorkloads, func(i, j int) bool {
		left, right := snapshot.KubernetesWorkloads[i], snapshot.KubernetesWorkloads[j]
		if left.Namespace != right.Namespace {
			return left.Namespace < right.Namespace
		}
		if left.Kind != right.Kind {
			return left.Kind < right.Kind
		}
		return left.Name < right.Name
	})
	return nil
}

func parseKubernetesManifest(data []byte) ([]LocalKubernetesWorkload, bool) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	workloads := make([]LocalKubernetesWorkload, 0)
	valid := true
	for document := 0; document < maxKubernetesManifestDocs; document++ {
		var root yaml.Node
		if err := decoder.Decode(&root); err != nil {
			if errors.Is(err, io.EOF) {
				return workloads, valid
			}
			return workloads, false
		}
		if len(root.Content) == 0 {
			continue
		}
		nodeCount := 0
		if !safeKubernetesYAMLNode(&root, &nodeCount) || nodeCount > maxKubernetesManifestNodes {
			return workloads, false
		}
		workload, recognized, ok := parseKubernetesWorkloadNode(&root)
		if !ok {
			valid = false
			continue
		}
		if recognized {
			workloads = append(workloads, workload)
		}
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err == nil {
		return workloads, false
	} else if !errors.Is(err, io.EOF) {
		return workloads, false
	}
	return workloads, valid
}

func safeKubernetesYAMLNode(node *yaml.Node, count *int) bool {
	if node == nil || node.Kind == yaml.AliasNode {
		return false
	}
	(*count)++
	if *count > maxKubernetesManifestNodes {
		return false
	}
	if node.Kind == yaml.MappingNode {
		if len(node.Content)%2 != 0 {
			return false
		}
		keys := make(map[string]struct{}, len(node.Content)/2)
		for index := 0; index < len(node.Content); index += 2 {
			key := node.Content[index]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return false
			}
			if _, duplicate := keys[key.Value]; duplicate {
				return false
			}
			keys[key.Value] = struct{}{}
		}
	}
	for _, child := range node.Content {
		if !safeKubernetesYAMLNode(child, count) {
			return false
		}
	}
	return true
}

func parseKubernetesWorkloadNode(document *yaml.Node) (LocalKubernetesWorkload, bool, bool) {
	root := document
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return LocalKubernetesWorkload{}, false, true
	}
	kind, _ := kubernetesScalar(kubernetesMappingValue(root, "kind"))
	if !kubernetesWorkloadKind(kind) {
		return LocalKubernetesWorkload{}, false, true
	}
	metadata := kubernetesMappingValue(root, "metadata")
	name, _ := kubernetesScalar(kubernetesMappingValue(metadata, "name"))
	if strings.TrimSpace(name) == "" {
		return LocalKubernetesWorkload{}, true, false
	}
	namespace, _ := kubernetesScalar(kubernetesMappingValue(metadata, "namespace"))
	if strings.TrimSpace(namespace) == "" {
		namespace = "default"
	}
	workloadSpec := kubernetesMappingValue(root, "spec")
	var podSpec *yaml.Node
	switch kind {
	case "Pod":
		podSpec = workloadSpec
	case "CronJob":
		podSpec = kubernetesPath(workloadSpec, "jobTemplate", "spec", "template", "spec")
	default:
		podSpec = kubernetesPath(workloadSpec, "template", "spec")
	}
	if podSpec == nil || podSpec.Kind != yaml.MappingNode {
		return LocalKubernetesWorkload{}, true, false
	}
	workload := LocalKubernetesWorkload{
		Kind: boundedLocalValue(kind, 48), Namespace: boundedLocalValue(namespace, 128), Name: boundedLocalValue(name, 128),
	}
	var ok bool
	if workload.HostPID, ok = kubernetesOptionalBool(kubernetesMappingValue(podSpec, "hostPID")); !ok {
		return LocalKubernetesWorkload{}, true, false
	}
	if workload.HostNetwork, ok = kubernetesOptionalBool(kubernetesMappingValue(podSpec, "hostNetwork")); !ok {
		return LocalKubernetesWorkload{}, true, false
	}
	if workload.HostIPC, ok = kubernetesOptionalBool(kubernetesMappingValue(podSpec, "hostIPC")); !ok {
		return LocalKubernetesWorkload{}, true, false
	}
	podSecurityContext := kubernetesMappingValue(podSpec, "securityContext")
	if podSecurityContext != nil && podSecurityContext.Kind != yaml.MappingNode {
		return LocalKubernetesWorkload{}, true, false
	}
	volumeMap, ok := kubernetesHostVolumes(kubernetesMappingValue(podSpec, "volumes"))
	if !ok {
		return LocalKubernetesWorkload{}, true, false
	}
	for _, field := range []string{"containers", "initContainers", "ephemeralContainers"} {
		containerNodes, valid := kubernetesOptionalSequence(kubernetesMappingValue(podSpec, field))
		if !valid {
			return LocalKubernetesWorkload{}, true, false
		}
		for _, containerNode := range containerNodes {
			if len(workload.Containers) >= maxKubernetesContainers {
				return workload, true, false
			}
			container, ok := parseKubernetesContainer(containerNode, podSecurityContext, volumeMap)
			if !ok {
				return workload, true, false
			}
			workload.Containers = append(workload.Containers, container)
		}
	}
	return workload, true, true
}

func kubernetesWorkloadKind(kind string) bool {
	switch kind {
	case "Pod", "Deployment", "DaemonSet", "StatefulSet", "ReplicaSet", "ReplicationController", "Job", "CronJob":
		return true
	default:
		return false
	}
}

func parseKubernetesContainer(node, podSecurityContext *yaml.Node, volumes map[string]kubernetesHostVolume) (LocalKubernetesContainer, bool) {
	if node == nil || node.Kind != yaml.MappingNode {
		return LocalKubernetesContainer{}, false
	}
	name, _ := kubernetesScalar(kubernetesMappingValue(node, "name"))
	if strings.TrimSpace(name) == "" {
		return LocalKubernetesContainer{}, false
	}
	containerSecurityContext := kubernetesMappingValue(node, "securityContext")
	if containerSecurityContext != nil && containerSecurityContext.Kind != yaml.MappingNode {
		return LocalKubernetesContainer{}, false
	}
	user := kubernetesMappingValue(containerSecurityContext, "runAsUser")
	if user == nil {
		user = kubernetesMappingValue(podSecurityContext, "runAsUser")
	}
	runAsUser, hasRunAsUser, ok := kubernetesOptionalInteger(user)
	if !ok {
		return LocalKubernetesContainer{}, false
	}
	privileged, ok := kubernetesOptionalBool(kubernetesMappingValue(containerSecurityContext, "privileged"))
	if !ok {
		return LocalKubernetesContainer{}, false
	}
	allowEscalation, ok := kubernetesOptionalBool(kubernetesMappingValue(containerSecurityContext, "allowPrivilegeEscalation"))
	if !ok {
		return LocalKubernetesContainer{}, false
	}
	image := ""
	if imageNode := kubernetesMappingValue(node, "image"); imageNode != nil {
		image, ok = kubernetesScalar(imageNode)
		if !ok {
			return LocalKubernetesContainer{}, false
		}
	}
	unconfined, ok := kubernetesOptionalUnconfinedProfile(containerSecurityContext)
	if !ok {
		return LocalKubernetesContainer{}, false
	}
	if podUnconfined, valid := kubernetesOptionalUnconfinedProfile(podSecurityContext); !valid {
		return LocalKubernetesContainer{}, false
	} else {
		unconfined = unconfined || podUnconfined
	}
	capabilities := kubernetesMappingValue(containerSecurityContext, "capabilities")
	if capabilities != nil && capabilities.Kind != yaml.MappingNode {
		return LocalKubernetesContainer{}, false
	}
	capabilityNodes, ok := kubernetesOptionalSequence(kubernetesMappingValue(capabilities, "add"))
	if !ok {
		return LocalKubernetesContainer{}, false
	}
	capabilityNames := make([]string, 0, len(capabilityNodes))
	for _, capabilityNode := range capabilityNodes {
		capability, valid := kubernetesScalar(capabilityNode)
		if !valid {
			return LocalKubernetesContainer{}, false
		}
		capabilityNames = append(capabilityNames, capability)
	}
	container := LocalKubernetesContainer{
		Name:                      boundedLocalValue(name, 128),
		Image:                     boundedLocalValue(image, 256),
		Privileged:                privileged,
		RunsAsRoot:                hasRunAsUser && runAsUser == 0,
		AllowPrivilegeEscalation:  allowEscalation,
		UnconfinedSecurityProfile: unconfined,
		DangerousCapabilities:     dangerousContainerCapabilities(capabilityNames),
	}
	if value, exists, valid := kubernetesOptionalBoolValue(kubernetesMappingValue(containerSecurityContext, "readOnlyRootFilesystem")); !valid {
		return LocalKubernetesContainer{}, false
	} else if exists {
		writable := !value
		container.WritableRootFS = &writable
	}
	portNodes, ok := kubernetesOptionalSequence(kubernetesMappingValue(node, "ports"))
	if !ok {
		return LocalKubernetesContainer{}, false
	}
	for _, portNode := range portNodes {
		if portNode.Kind != yaml.MappingNode {
			return LocalKubernetesContainer{}, false
		}
		port, exists, valid := kubernetesOptionalIntegerValue(kubernetesMappingValue(portNode, "hostPort"))
		if !valid || exists && (port < 0 || port > 65535) {
			return LocalKubernetesContainer{}, false
		}
		if exists && port > 0 {
			container.HostPorts = append(container.HostPorts, port)
		}
	}
	container.HostPorts = uniqueSortedInts(container.HostPorts)
	mountNodes, ok := kubernetesOptionalSequence(kubernetesMappingValue(node, "volumeMounts"))
	if !ok {
		return LocalKubernetesContainer{}, false
	}
	for _, mountNode := range mountNodes {
		if mountNode.Kind != yaml.MappingNode {
			return LocalKubernetesContainer{}, false
		}
		volumeName, valid := kubernetesScalar(kubernetesMappingValue(mountNode, "name"))
		if !valid || volumeName == "" {
			return LocalKubernetesContainer{}, false
		}
		volume, exists := volumes[volumeName]
		if !exists {
			return LocalKubernetesContainer{}, false
		}
		readOnly, valid := kubernetesOptionalBool(kubernetesMappingValue(mountNode, "readOnly"))
		if !valid {
			return LocalKubernetesContainer{}, false
		}
		if !volume.hostPath {
			continue
		}
		container.Mounts = append(container.Mounts, LocalKubernetesMount{
			HostPath: true, ReadWrite: !readOnly, Sensitive: volume.sensitive, RuntimeSocket: volume.socket,
		})
	}
	return container, true
}

func kubernetesHostVolumes(node *yaml.Node) (map[string]kubernetesHostVolume, bool) {
	result := make(map[string]kubernetesHostVolume)
	volumeNodes, ok := kubernetesOptionalSequence(node)
	if !ok {
		return nil, false
	}
	for _, volumeNode := range volumeNodes {
		if volumeNode.Kind != yaml.MappingNode {
			return nil, false
		}
		name, valid := kubernetesScalar(kubernetesMappingValue(volumeNode, "name"))
		if !valid || name == "" {
			return nil, false
		}
		hostPath := kubernetesMappingValue(volumeNode, "hostPath")
		volume := kubernetesHostVolume{}
		if hostPath != nil {
			if hostPath.Kind != yaml.MappingNode {
				return nil, false
			}
			path, valid := kubernetesScalar(kubernetesMappingValue(hostPath, "path"))
			if !valid || path == "" {
				return nil, false
			}
			hostPathType := kubernetesMappingValue(hostPath, "type")
			typeName := ""
			if hostPathType != nil {
				typeName, valid = kubernetesScalar(hostPathType)
				if !valid {
					return nil, false
				}
			}
			volume.hostPath = true
			volume.socket = strings.EqualFold(strings.TrimSpace(typeName), "Socket") && isKubernetesRuntimeSocket(path)
			volume.sensitive = isSensitiveMountPath(path) || volume.socket
		}
		result[name] = volume
	}
	return result, true
}

func kubernetesOptionalUnconfinedProfile(securityContext *yaml.Node) (bool, bool) {
	if securityContext == nil {
		return false, true
	}
	if securityContext.Kind != yaml.MappingNode {
		return false, false
	}
	profile := kubernetesMappingValue(securityContext, "seccompProfile")
	if profile == nil {
		return false, true
	}
	if profile.Kind != yaml.MappingNode {
		return false, false
	}
	typeNode := kubernetesMappingValue(profile, "type")
	if typeNode == nil {
		return false, false
	}
	typeName, ok := kubernetesScalar(typeNode)
	return ok && strings.EqualFold(strings.TrimSpace(typeName), "Unconfined"), ok
}

func isKubernetesRuntimeSocket(path string) bool {
	base := strings.ToLower(filepath.Base(filepath.Clean(strings.TrimSpace(path))))
	switch base {
	case "docker.sock", "podman.sock", "containerd.sock", "crio.sock", "cri-dockerd.sock":
		return true
	default:
		return false
	}
}

func kubernetesMappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Kind == yaml.ScalarNode && node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}
	return nil
}

func kubernetesPath(node *yaml.Node, keys ...string) *yaml.Node {
	for _, key := range keys {
		node = kubernetesMappingValue(node, key)
		if node == nil {
			return nil
		}
	}
	return node
}

func kubernetesScalar(node *yaml.Node) (string, bool) {
	if node == nil || node.Kind != yaml.ScalarNode {
		return "", false
	}
	return node.Value, true
}

func kubernetesOptionalBool(node *yaml.Node) (bool, bool) {
	value, _, ok := kubernetesOptionalBoolValue(node)
	return value, ok
}

func kubernetesOptionalBoolValue(node *yaml.Node) (bool, bool, bool) {
	if node == nil || node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return false, false, true
	}
	value, ok := kubernetesScalar(node)
	if !ok {
		return false, false, false
	}
	parsed, err := strconv.ParseBool(value)
	return parsed, true, err == nil
}

func kubernetesOptionalInteger(node *yaml.Node) (int, bool, bool) {
	return kubernetesOptionalIntegerValue(node)
}

func kubernetesOptionalIntegerValue(node *yaml.Node) (int, bool, bool) {
	if node == nil || node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return 0, false, true
	}
	value, ok := kubernetesScalar(node)
	if !ok {
		return 0, false, false
	}
	parsed, err := strconv.Atoi(value)
	return parsed, true, err == nil
}

func kubernetesOptionalSequence(node *yaml.Node) ([]*yaml.Node, bool) {
	if node == nil || node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil, true
	}
	if node.Kind != yaml.SequenceNode {
		return nil, false
	}
	return node.Content, true
}

func uniqueSortedInts(values []int) []int {
	sort.Ints(values)
	result := values[:0]
	for _, value := range values {
		if len(result) == 0 || result[len(result)-1] != value {
			result = append(result, value)
		}
	}
	return result
}
