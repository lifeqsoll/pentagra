package serviceapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	searchModule      = "search-api-audit"
	dockerModule      = "docker-api-audit"
	kubernetesModule  = "kubernetes-api-audit"
	maxAPIResponse    = 32 << 10
	maxJSONDepth      = 64
	maxListedItems    = 1
	dockerVersionPath = "/version"
	kubeVersionPath   = "/version"
)

var (
	serviceVersionPattern   = regexp.MustCompile(`^v?[0-9]{1,4}\.[0-9]{1,4}(?:\.[0-9]{1,4})?(?:[-+][A-Za-z0-9.-]{1,64})?$`)
	dockerAPIVersionPattern = regexp.MustCompile(`^1\.[0-9]{1,3}$`)
	kubeNamespacePattern    = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
)

type parsedMetadata struct {
	Product    string
	Version    string
	APIVersion string
	ItemKind   string
	ItemCount  *int
}

func parsePayload(module string, body []byte) (parsedMetadata, error) {
	if len(body) == 0 || len(body) > maxAPIResponse {
		return parsedMetadata{}, errors.New("API response body is empty or exceeds the configured size limit")
	}
	if err := validateUniqueJSON(body); err != nil {
		return parsedMetadata{}, errors.New("API response is not unambiguous JSON")
	}
	switch module {
	case searchModule:
		return parseSearchRoot(body)
	case dockerModule:
		return parseDockerPayload(body)
	case kubernetesModule:
		return parseKubernetesPayload(body)
	default:
		return parsedMetadata{}, errors.New("unknown service API module")
	}
}

func parseSearchRoot(body []byte) (parsedMetadata, error) {
	var response struct {
		Version struct {
			Number       string `json:"number"`
			Distribution string `json:"distribution"`
		} `json:"version"`
		Tagline string `json:"tagline"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return parsedMetadata{}, errors.New("search root response is malformed")
	}
	if !serviceVersionPattern.MatchString(response.Version.Number) {
		return parsedMetadata{}, errors.New("search root response has no validated version")
	}
	product := ""
	switch {
	case equalFoldTrimmed(response.Version.Distribution, "opensearch"):
		product = "opensearch"
	case response.Tagline == "You Know, for Search":
		product = "elasticsearch"
	case response.Tagline == "The OpenSearch Project: https://opensearch.org/":
		product = "opensearch"
	default:
		return parsedMetadata{}, errors.New("search root response does not identify Elasticsearch or OpenSearch")
	}
	return parsedMetadata{Product: product, Version: response.Version.Number}, nil
}

func parseDockerPayload(body []byte) (parsedMetadata, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return parsedMetadata{}, errors.New("Docker API response is empty")
	}
	if trimmed[0] == '[' {
		var entries []json.RawMessage
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return parsedMetadata{}, errors.New("Docker container-list response is malformed")
		}
		if len(entries) > maxListedItems {
			return parsedMetadata{}, errors.New("Docker API ignored the one-container result limit")
		}
		for _, entry := range entries {
			var item struct {
				ID    string   `json:"Id"`
				Names []string `json:"Names"`
			}
			if err := json.Unmarshal(entry, &item); err != nil || item.ID == "" || len(item.Names) == 0 {
				return parsedMetadata{}, errors.New("Docker container-list entry is malformed")
			}
			for _, name := range item.Names {
				if name == "" {
					return parsedMetadata{}, errors.New("Docker container-list entry has an empty name")
				}
			}
		}
		count := len(entries)
		return parsedMetadata{Product: "docker", ItemKind: "containers", ItemCount: &count}, nil
	}
	var response struct {
		Version    string `json:"Version"`
		APIVersion string `json:"ApiVersion"`
	}
	if err := json.Unmarshal(trimmed, &response); err != nil {
		return parsedMetadata{}, errors.New("Docker version response is malformed")
	}
	if !serviceVersionPattern.MatchString(response.Version) || !dockerAPIVersionPattern.MatchString(response.APIVersion) {
		return parsedMetadata{}, errors.New("Docker version response has invalid version metadata")
	}
	return parsedMetadata{Product: "docker", Version: response.Version, APIVersion: response.APIVersion}, nil
}

func parseKubernetesPayload(body []byte) (parsedMetadata, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return parsedMetadata{}, errors.New("Kubernetes API response is empty")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return parsedMetadata{}, errors.New("Kubernetes API response is malformed")
	}
	if _, hasGitVersion := fields["gitVersion"]; hasGitVersion {
		var response struct {
			GitVersion string `json:"gitVersion"`
		}
		if err := json.Unmarshal(trimmed, &response); err != nil || !serviceVersionPattern.MatchString(response.GitVersion) {
			return parsedMetadata{}, errors.New("Kubernetes version response has invalid version metadata")
		}
		return parsedMetadata{Product: "kubernetes", Version: response.GitVersion}, nil
	}
	var response struct {
		APIVersion string            `json:"apiVersion"`
		Kind       string            `json:"kind"`
		Items      []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(trimmed, &response); err != nil || response.APIVersion != "v1" || response.Kind != "NamespaceList" {
		return parsedMetadata{}, errors.New("Kubernetes namespace-list response has an unexpected shape")
	}
	if len(response.Items) > maxListedItems {
		return parsedMetadata{}, errors.New("Kubernetes API ignored the one-namespace result limit")
	}
	for _, entry := range response.Items {
		var item struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(entry, &item); err != nil || !kubeNamespacePattern.MatchString(item.Metadata.Name) {
			return parsedMetadata{}, errors.New("Kubernetes namespace-list entry is malformed")
		}
	}
	count := len(response.Items)
	return parsedMetadata{Product: "kubernetes", ItemKind: "namespaces", ItemCount: &count}, nil
}

func validateUniqueJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := consumeJSONValue(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return errors.New("JSON has trailing data")
		}
		return fmt.Errorf("JSON trailing data: %w", err)
	}
	return nil
}

func consumeJSONValue(decoder *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("JSON nesting exceeds the parser limit")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, compound := token.(json.Delim)
	if !compound {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("JSON object key is not a string")
			}
			if _, exists := seen[key]; exists {
				return errors.New("JSON object contains a duplicate key")
			}
			seen[key] = struct{}{}
			if err := consumeJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		ending, err := decoder.Token()
		if err != nil || ending != json.Delim('}') {
			return errors.New("JSON object is not terminated")
		}
	case '[':
		for decoder.More() {
			if err := consumeJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		ending, err := decoder.Token()
		if err != nil || ending != json.Delim(']') {
			return errors.New("JSON array is not terminated")
		}
	default:
		return errors.New("JSON has an unexpected delimiter")
	}
	return nil
}

func equalFoldTrimmed(left, right string) bool {
	return strings.EqualFold(strings.TrimSpace(left), strings.TrimSpace(right))
}
