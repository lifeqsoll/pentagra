package webdiscovery

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

const (
	maxObjectCandidateBodyBytes = 1 << 20
	maxObjectCandidateCount     = 32
	maxObjectCandidateDepth     = 32
	maxObjectCandidateJSONNodes = 20000
	maxObjectCandidateIDBytes   = 128
)

var (
	objectCandidateIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	objectCandidateNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	objectCandidateCamelCase   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

type objectCandidate struct {
	ObjectSet   string
	IDField     string
	ID          string
	Fingerprint string
}

// extractObjectCandidates reads IDs only from direct members of a bounded JSON
// collection or detail object. The response body is used in memory and is
// never copied into the returned candidates.
func extractObjectCandidates(body []byte, mediaType, collectionPath, pathParameter string, maxCandidates int) ([]objectCandidate, error) {
	if len(body) == 0 || len(body) > maxObjectCandidateBodyBytes {
		return nil, errors.New("object candidate response exceeds the body limit")
	}
	if !isJSONMediaType(mediaType) {
		return nil, errors.New("object candidate response is not JSON")
	}
	if maxCandidates < 1 {
		return nil, errors.New("object candidate limit must be positive")
	}
	if maxCandidates > maxObjectCandidateCount {
		maxCandidates = maxObjectCandidateCount
	}
	if !validObjectCandidateField(pathParameter) {
		return nil, errors.New("object candidate path parameter is invalid")
	}
	if isSensitiveObjectCandidateField(pathParameter) {
		return nil, errors.New("object candidate path parameter is sensitive")
	}
	objectSet, detail, err := objectCandidateSet(collectionPath, pathParameter)
	if err != nil {
		return nil, err
	}

	document, err := decodeUniqueObjectCandidateJSON(body)
	if err != nil {
		return nil, err
	}

	objects, err := objectCandidateObjects(document, objectSet, detail)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]objectCandidate, len(objects))
	for _, object := range objects {
		candidate, found, err := objectCandidateFromObject(object, objectSet, pathParameter)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		canonical, err := json.Marshal(object)
		if err != nil {
			return nil, errors.New("object candidate could not be canonicalized")
		}
		fingerprint := sha256.Sum256(canonical)
		candidate.Fingerprint = hex.EncodeToString(fingerprint[:])
		key := candidate.ObjectSet + "\x00" + candidate.IDField + "\x00" + candidate.ID
		if prior, exists := byKey[key]; exists {
			if prior.Fingerprint != candidate.Fingerprint {
				return nil, errors.New("duplicate object candidate has conflicting response data")
			}
			continue
		}
		byKey[key] = candidate
	}

	candidates := make([]objectCandidate, 0, len(byKey))
	for _, candidate := range byKey {
		candidates = append(candidates, candidate)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].ObjectSet != candidates[j].ObjectSet {
			return candidates[i].ObjectSet < candidates[j].ObjectSet
		}
		if candidates[i].IDField != candidates[j].IDField {
			return candidates[i].IDField < candidates[j].IDField
		}
		return candidates[i].ID < candidates[j].ID
	})
	if len(candidates) > maxCandidates {
		return nil, fmt.Errorf("object candidate limit exceeded")
	}
	return candidates, nil
}

func isJSONMediaType(mediaType string) bool {
	mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

func validObjectCandidateField(value string) bool {
	return objectCandidateNamePattern.MatchString(value)
}

func isSensitiveObjectCandidateField(value string) bool {
	value = objectCandidateCamelCase.ReplaceAllString(strings.TrimSpace(value), `${1}_${2}`)
	value = strings.ToLower(value)
	for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == '_' || r == '-' }) {
		switch part {
		case "token", "secret", "password", "passwd", "cookie", "credential", "auth", "key", "apikey", "accesstoken", "sessionid", "email", "phone", "ssn", "card", "session", "sid":
			return true
		}
	}
	return false
}

func objectCandidateSet(rawPath, pathParameter string) (string, bool, error) {
	if rawPath == "" || !strings.HasPrefix(rawPath, "/") || strings.ContainsAny(rawPath, "?#%\\") {
		return "", false, errors.New("object candidate collection path is unsafe")
	}
	segments := strings.Split(strings.Trim(rawPath, "/"), "/")
	if len(segments) == 0 || segments[0] == "" {
		return "", false, errors.New("object candidate collection path is invalid")
	}
	detail := false
	if last := segments[len(segments)-1]; last == "{"+pathParameter+"}" {
		detail = true
		segments = segments[:len(segments)-1]
	}
	if len(segments) == 0 {
		return "", false, errors.New("object candidate collection path is invalid")
	}
	for _, segment := range segments {
		if !validObjectCandidateField(segment) || isSensitiveObjectCandidateField(segment) {
			return "", false, errors.New("object candidate collection path is unsafe")
		}
	}
	return segments[len(segments)-1], detail, nil
}

func objectCandidateObjects(document any, objectSet string, detail bool) ([]map[string]any, error) {
	switch value := document.(type) {
	case []any:
		return directObjectCandidateMembers(value)
	case map[string]any:
		if detail {
			return []map[string]any{value}, nil
		}
		collection, ok := value[objectSet]
		if !ok {
			return nil, errors.New("object candidate response has no matching collection")
		}
		array, ok := collection.([]any)
		if !ok {
			return nil, errors.New("object candidate collection is not an array")
		}
		return directObjectCandidateMembers(array)
	default:
		return nil, errors.New("object candidate response has an unsupported JSON shape")
	}
}

func directObjectCandidateMembers(values []any) ([]map[string]any, error) {
	objects := make([]map[string]any, 0, len(values))
	for _, value := range values {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, errors.New("object candidate collection contains a non-object item")
		}
		objects = append(objects, object)
	}
	return objects, nil
}

func objectCandidateFromObject(object map[string]any, objectSet, pathParameter string) (objectCandidate, bool, error) {
	var idField string
	var idValue string
	for _, field := range []string{"id", pathParameter} {
		if field == "id" && pathParameter == "id" && idField != "" {
			continue
		}
		value, exists := object[field]
		if !exists {
			continue
		}
		if isSensitiveObjectCandidateField(field) {
			return objectCandidate{}, false, errors.New("object candidate identifier field is sensitive")
		}
		id, ok := scalarObjectCandidateID(value)
		if !ok {
			return objectCandidate{}, false, errors.New("object candidate identifier is invalid")
		}
		if idField != "" && idValue != id {
			return objectCandidate{}, false, errors.New("object candidate has ambiguous identifier fields")
		}
		idField, idValue = field, id
	}
	if idField == "" {
		return objectCandidate{}, false, nil
	}
	if pathParameter != "id" {
		if _, present := object[pathParameter]; present {
			idField = pathParameter
		}
	}
	return objectCandidate{ObjectSet: objectSet, IDField: idField, ID: idValue}, true, nil
}

func scalarObjectCandidateID(value any) (string, bool) {
	var id string
	switch value := value.(type) {
	case string:
		id = value
	case json.Number:
		id = value.String()
	default:
		return "", false
	}
	if len(id) > maxObjectCandidateIDBytes || id == "." || id == ".." || !objectCandidateIDPattern.MatchString(id) {
		return "", false
	}
	return id, true
}

func decodeUniqueObjectCandidateJSON(body []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	nodes := 0
	document, err := decodeObjectCandidateJSONValue(decoder, 0, &nodes)
	if err != nil {
		return nil, errors.New("object candidate response is invalid or ambiguous JSON")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("object candidate response contains trailing JSON")
	}
	return document, nil
}

func decodeObjectCandidateJSONValue(decoder *json.Decoder, depth int, nodes *int) (any, error) {
	*nodes = *nodes + 1
	if depth > maxObjectCandidateDepth || *nodes > maxObjectCandidateJSONNodes {
		return nil, errors.New("object candidate JSON exceeds structural limits")
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		switch token.(type) {
		case nil, bool, string, json.Number:
			return token, nil
		default:
			return nil, errors.New("object candidate JSON contains an unsupported value")
		}
	}
	switch delimiter {
	case '{':
		object := make(map[string]any)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, errors.New("object candidate JSON has a non-string object key")
			}
			if _, duplicate := object[key]; duplicate {
				return nil, errors.New("object candidate JSON has duplicate object keys")
			}
			value, err := decodeObjectCandidateJSONValue(decoder, depth+1, nodes)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim('}') {
			return nil, errors.New("object candidate JSON object is not closed")
		}
		return object, nil
	case '[':
		array := make([]any, 0)
		for decoder.More() {
			value, err := decodeObjectCandidateJSONValue(decoder, depth+1, nodes)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim(']') {
			return nil, errors.New("object candidate JSON array is not closed")
		}
		return array, nil
	default:
		return nil, errors.New("object candidate JSON has an unexpected delimiter")
	}
}
