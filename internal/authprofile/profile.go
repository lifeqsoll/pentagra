// Package authprofile parses local actor definitions for authorized
// authenticated audits. It stores environment-variable names only; secret
// values are resolved by the caller at the point of use.
package authprofile

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

const MaxDocumentSize int64 = 1 << 20

const (
	maxActors              = 16
	maxSeedSets            = 32
	maxObjectIDs           = 100
	maxIdentifier          = 64
	maxObjectIDSize        = 128
	maxFunctionAccessRules = 32
)

var identifierPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
var objectIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

type Profile struct {
	Version        int                         `yaml:"version"`
	ID             string                      `yaml:"id"`
	Origin         string                      `yaml:"origin"`
	Actors         []Actor                     `yaml:"actors"`
	Discovery      Discovery                   `yaml:"discovery"`
	OptionalSeeds  []ObjectSeed                `yaml:"optional_seeds"`
	FunctionAccess []FunctionAccessExpectation `yaml:"function_access" json:"function_access,omitempty"`
}

type Actor struct {
	ID   string `yaml:"id"`
	Role string `yaml:"role"`
	Auth Auth   `yaml:"auth"`
}

// Auth contains credential references only. A strict decoder rejects fields
// such as token, cookie, password, or secret instead of accepting raw values.
type Auth struct {
	Type          string `yaml:"type"`
	TokenEnv      string `yaml:"token_env"`
	CookieEnv     string `yaml:"cookie_env"`
	LoginURL      string `yaml:"login_url"`
	UsernameField string `yaml:"username_field"`
	PasswordField string `yaml:"password_field"`
	UsernameEnv   string `yaml:"username_env"`
	PasswordEnv   string `yaml:"password_env"`
}

type Discovery struct {
	Routes       string `yaml:"routes"`
	OwnedObjects string `yaml:"owned_objects"`
}

type ObjectSeed struct {
	ActorID   string   `yaml:"actor_id"`
	ObjectSet string   `yaml:"object_set"`
	ObjectIDs []string `yaml:"object_ids"`
}

// FunctionAccessExpectation declares explicit GET access expectations for one
// exact, non-parameterized route. It contains roles only, never credentials.
type FunctionAccessExpectation struct {
	Path       string   `yaml:"path"`
	Method     string   `yaml:"method"`
	AllowRoles []string `yaml:"allow_roles"`
	DenyRoles  []string `yaml:"deny_roles"`
}

// Parse reads one bounded YAML document and validates it without resolving or
// retaining credential values.
func Parse(reader io.Reader) (Profile, error) {
	if reader == nil {
		return Profile{}, fmt.Errorf("auth-profile input is required")
	}
	data, err := io.ReadAll(io.LimitReader(reader, MaxDocumentSize+1))
	if err != nil {
		return Profile{}, fmt.Errorf("read auth-profile: input unavailable")
	}
	if int64(len(data)) > MaxDocumentSize {
		return Profile{}, fmt.Errorf("auth-profile exceeds the maximum size of %d bytes", MaxDocumentSize)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var profile Profile
	if err := decoder.Decode(&profile); err != nil {
		return Profile{}, fmt.Errorf("decode auth-profile YAML: invalid document")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return Profile{}, fmt.Errorf("decode auth-profile YAML: multiple documents are not supported")
	}
	normalized, err := normalize(profile)
	if err != nil {
		return Profile{}, err
	}
	return normalized, nil
}

// Load rejects symlinks and files readable by group/others before parsing a
// local auth-profile. On Windows, ACLs replace POSIX mode-bit checks.
func Load(path string) (Profile, error) {
	if strings.TrimSpace(path) == "" {
		return Profile{}, fmt.Errorf("auth-profile file path is required")
	}
	cleanPath := filepath.Clean(path)
	info, err := os.Lstat(cleanPath)
	if err != nil {
		return Profile{}, fmt.Errorf("read auth-profile file: unavailable")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return Profile{}, fmt.Errorf("auth-profile must be a regular, non-symlink file")
	}
	if runtime.GOOS != "windows" {
		permissions := info.Mode().Perm()
		if permissions&0o077 != 0 || permissions&0o111 != 0 || permissions&0o400 == 0 {
			return Profile{}, fmt.Errorf("auth-profile must be private to its owner and not executable")
		}
	}
	file, err := os.Open(cleanPath)
	if err != nil {
		return Profile{}, fmt.Errorf("read auth-profile file: unavailable")
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !os.SameFile(info, openedInfo) || !openedInfo.Mode().IsRegular() {
		return Profile{}, fmt.Errorf("auth-profile changed while opening")
	}
	return Parse(file)
}

// ValidateSecretReferences checks that all referenced environment variables
// are present and non-empty. It never returns their values.
func (profile Profile) ValidateSecretReferences(lookup func(string) (string, bool)) error {
	if lookup == nil {
		return fmt.Errorf("credential environment lookup is unavailable")
	}
	missing := 0
	for _, reference := range profile.secretReferences() {
		value, found := lookup(reference)
		if !found || strings.TrimSpace(value) == "" {
			missing++
		}
	}
	if missing != 0 {
		return fmt.Errorf("auth-profile has %d missing or empty credential environment reference(s)", missing)
	}
	return nil
}

// SecretReferenceCount returns the number of credential references without
// reading any environment values.
func (profile Profile) SecretReferenceCount() int {
	return len(profile.secretReferences())
}

func (profile Profile) secretReferences() []string {
	var references []string
	for _, actor := range profile.Actors {
		switch actor.Auth.Type {
		case "bearer-env":
			references = append(references, actor.Auth.TokenEnv)
		case "cookie-env":
			references = append(references, actor.Auth.CookieEnv)
		case "form-env":
			references = append(references, actor.Auth.UsernameEnv, actor.Auth.PasswordEnv)
		}
	}
	return references
}

func normalize(profile Profile) (Profile, error) {
	if profile.Version != 1 {
		return Profile{}, fmt.Errorf("auth-profile version must be 1")
	}
	profile.ID = strings.TrimSpace(profile.ID)
	if !validIdentifier(profile.ID) {
		return Profile{}, fmt.Errorf("auth-profile id is invalid")
	}
	origin, err := normalizeOrigin(profile.Origin)
	if err != nil {
		return Profile{}, fmt.Errorf("auth-profile origin is invalid")
	}
	profile.Origin = origin
	if len(profile.Actors) == 0 || len(profile.Actors) > maxActors {
		return Profile{}, fmt.Errorf("auth-profile must define between 1 and %d actors", maxActors)
	}
	actorIDs := make(map[string]struct{}, len(profile.Actors))
	actorRoles := make(map[string]struct{}, len(profile.Actors))
	environmentNames := make(map[string]struct{})
	for index := range profile.Actors {
		actor := &profile.Actors[index]
		actor.ID = strings.TrimSpace(actor.ID)
		actor.Role = strings.TrimSpace(actor.Role)
		if !validIdentifier(actor.ID) || !validIdentifier(actor.Role) {
			return Profile{}, fmt.Errorf("auth-profile actor %d has an invalid id or role", index+1)
		}
		if _, duplicate := actorIDs[actor.ID]; duplicate {
			return Profile{}, fmt.Errorf("auth-profile actor ids must be unique")
		}
		actorIDs[actor.ID] = struct{}{}
		actorRoles[actor.Role] = struct{}{}
		if err := normalizeAuth(&actor.Auth, origin); err != nil {
			return Profile{}, fmt.Errorf("auth-profile actor %q: %w", actor.ID, err)
		}
		for _, reference := range actorReferences(actor.Auth) {
			if !validEnvironmentName(reference) {
				return Profile{}, fmt.Errorf("auth-profile actor %q has an invalid credential environment reference", actor.ID)
			}
			if _, duplicate := environmentNames[reference]; duplicate {
				return Profile{}, fmt.Errorf("auth-profile credential environment references must be unique")
			}
			environmentNames[reference] = struct{}{}
		}
	}
	if profile.Discovery.Routes == "" {
		profile.Discovery.Routes = "auto"
	}
	if profile.Discovery.OwnedObjects == "" {
		profile.Discovery.OwnedObjects = "auto"
	}
	if profile.Discovery.Routes != "auto" || profile.Discovery.OwnedObjects != "auto" {
		return Profile{}, fmt.Errorf("auth-profile discovery routes and owned_objects must be auto")
	}
	if len(profile.OptionalSeeds) > maxSeedSets {
		return Profile{}, fmt.Errorf("auth-profile has too many optional object seeds")
	}
	for index := range profile.OptionalSeeds {
		seed := &profile.OptionalSeeds[index]
		seed.ActorID = strings.TrimSpace(seed.ActorID)
		seed.ObjectSet = strings.TrimSpace(seed.ObjectSet)
		if _, ok := actorIDs[seed.ActorID]; !ok {
			return Profile{}, fmt.Errorf("auth-profile optional seed %d references an unknown actor", index+1)
		}
		if !validIdentifier(seed.ObjectSet) || len(seed.ObjectIDs) == 0 || len(seed.ObjectIDs) > maxObjectIDs {
			return Profile{}, fmt.Errorf("auth-profile optional seed %d has an invalid object set or object count", index+1)
		}
		seen := make(map[string]struct{}, len(seed.ObjectIDs))
		for _, objectID := range seed.ObjectIDs {
			if !objectIDPattern.MatchString(objectID) || len(objectID) > maxObjectIDSize {
				return Profile{}, fmt.Errorf("auth-profile optional seed %d contains an invalid object id", index+1)
			}
			if _, duplicate := seen[objectID]; duplicate {
				return Profile{}, fmt.Errorf("auth-profile optional seed %d contains duplicate object ids", index+1)
			}
			seen[objectID] = struct{}{}
		}
	}
	if err := normalizeFunctionAccess(&profile.FunctionAccess, actorRoles); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func normalizeFunctionAccess(expectations *[]FunctionAccessExpectation, actorRoles map[string]struct{}) error {
	if expectations == nil || len(*expectations) == 0 {
		if expectations != nil {
			*expectations = nil
		}
		return nil
	}
	if len(*expectations) > maxFunctionAccessRules {
		return fmt.Errorf("auth-profile has too many function-access expectations")
	}
	seen := make(map[string]struct{}, len(*expectations))
	for index := range *expectations {
		expectation := &(*expectations)[index]
		expectation.Path = strings.TrimSpace(expectation.Path)
		expectation.Method = strings.ToUpper(strings.TrimSpace(expectation.Method))
		if expectation.Method != "GET" {
			return fmt.Errorf("auth-profile function-access expectation %d must use GET", index+1)
		}
		if err := validateFunctionAccessPath(expectation.Path); err != nil {
			return fmt.Errorf("auth-profile function-access expectation %d has an unsafe path", index+1)
		}
		allowRoles, err := normalizeFunctionAccessRoles(expectation.AllowRoles, actorRoles)
		if err != nil || len(allowRoles) == 0 {
			return fmt.Errorf("auth-profile function-access expectation %d requires known, unique allow_roles", index+1)
		}
		denyRoles, err := normalizeFunctionAccessRoles(expectation.DenyRoles, actorRoles)
		if err != nil || len(denyRoles) == 0 {
			return fmt.Errorf("auth-profile function-access expectation %d requires known, unique deny_roles", index+1)
		}
		allowSet := make(map[string]struct{}, len(allowRoles))
		for _, role := range allowRoles {
			allowSet[role] = struct{}{}
		}
		for _, role := range denyRoles {
			if _, overlap := allowSet[role]; overlap {
				return fmt.Errorf("auth-profile function-access expectation %d has overlapping roles", index+1)
			}
		}
		key := expectation.Method + "\x00" + expectation.Path
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("auth-profile function-access method and path mappings must be unique")
		}
		seen[key] = struct{}{}
		expectation.AllowRoles = allowRoles
		expectation.DenyRoles = denyRoles
	}
	sort.Slice(*expectations, func(i, j int) bool {
		if (*expectations)[i].Method != (*expectations)[j].Method {
			return (*expectations)[i].Method < (*expectations)[j].Method
		}
		return (*expectations)[i].Path < (*expectations)[j].Path
	})
	return nil
}

func normalizeFunctionAccessRoles(roles []string, actorRoles map[string]struct{}) ([]string, error) {
	if len(roles) == 0 || len(roles) > maxActors {
		return nil, fmt.Errorf("role list is empty or too large")
	}
	seen := make(map[string]struct{}, len(roles))
	normalized := make([]string, 0, len(roles))
	for _, role := range roles {
		role = strings.TrimSpace(role)
		if !validIdentifier(role) {
			return nil, fmt.Errorf("role name is invalid")
		}
		if _, known := actorRoles[role]; !known {
			return nil, fmt.Errorf("role is not defined by an actor")
		}
		if _, exists := seen[role]; exists {
			return nil, fmt.Errorf("role list contains a duplicate")
		}
		seen[role] = struct{}{}
		normalized = append(normalized, role)
	}
	sort.Strings(normalized)
	return normalized, nil
}

func validateFunctionAccessPath(path string) error {
	if path == "/" {
		return nil
	}
	if path == "" || len(path) > 512 || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#%\\") || strings.Contains(path, "//") {
		return fmt.Errorf("path is not an exact safe absolute route")
	}
	for _, segment := range strings.Split(strings.Trim(path, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("path contains an unsafe segment")
		}
		for _, character := range segment {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("._~-", character)) {
				return fmt.Errorf("path contains a non-literal segment")
			}
		}
		if isUnsafeFunctionAccessSegment(segment) {
			return fmt.Errorf("path contains an action-like segment")
		}
	}
	return nil
}

func isUnsafeFunctionAccessSegment(segment string) bool {
	switch strings.ToLower(segment) {
	case "logout", "signout", "delete", "remove", "unsubscribe", "checkout", "purchase", "payment", "transfer", "send", "invite", "confirm", "activate":
		return true
	default:
		return false
	}
}

func normalizeAuth(auth *Auth, profileOrigin string) error {
	if auth == nil {
		return fmt.Errorf("auth settings are required")
	}
	auth.Type = strings.ToLower(strings.TrimSpace(auth.Type))
	auth.TokenEnv = strings.TrimSpace(auth.TokenEnv)
	auth.CookieEnv = strings.TrimSpace(auth.CookieEnv)
	auth.LoginURL = strings.TrimSpace(auth.LoginURL)
	auth.UsernameField = strings.TrimSpace(auth.UsernameField)
	auth.PasswordField = strings.TrimSpace(auth.PasswordField)
	auth.UsernameEnv = strings.TrimSpace(auth.UsernameEnv)
	auth.PasswordEnv = strings.TrimSpace(auth.PasswordEnv)
	switch auth.Type {
	case "bearer-env":
		if auth.TokenEnv == "" || hasAny(auth.CookieEnv, auth.LoginURL, auth.UsernameField, auth.PasswordField, auth.UsernameEnv, auth.PasswordEnv) {
			return fmt.Errorf("bearer-env auth requires only token_env")
		}
	case "cookie-env":
		if auth.CookieEnv == "" || hasAny(auth.TokenEnv, auth.LoginURL, auth.UsernameField, auth.PasswordField, auth.UsernameEnv, auth.PasswordEnv) {
			return fmt.Errorf("cookie-env auth requires only cookie_env")
		}
	case "form-env":
		if hasAny(auth.TokenEnv, auth.CookieEnv) || auth.LoginURL == "" || auth.UsernameField == "" || auth.PasswordField == "" || auth.UsernameEnv == "" || auth.PasswordEnv == "" {
			return fmt.Errorf("form-env auth requires login_url, field names, username_env, and password_env")
		}
		if !validFieldName(auth.UsernameField) || !validFieldName(auth.PasswordField) {
			return fmt.Errorf("form-env field names are invalid")
		}
		if err := validateLoginURL(auth.LoginURL, profileOrigin); err != nil {
			return err
		}
	default:
		return fmt.Errorf("auth type is unsupported")
	}
	return nil
}

func validateLoginURL(raw, profileOrigin string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Host == "" || parsed.Path == "" {
		return fmt.Errorf("form-env login_url must be an absolute in-origin URL without credentials, query, or fragment")
	}
	loginOrigin, err := normalizeOrigin(parsed.Scheme + "://" + parsed.Host)
	if err != nil || loginOrigin != profileOrigin {
		return fmt.Errorf("form-env login_url must use the auth-profile origin")
	}
	return nil
}

func normalizeOrigin(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.User != nil || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("invalid origin")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("invalid origin scheme")
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if !validHost(host) {
		return "", fmt.Errorf("invalid origin host")
	}
	port := parsed.Port()
	if port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return "", fmt.Errorf("invalid origin port")
		}
		if scheme == "https" && portNumber == 443 || scheme == "http" && portNumber == 80 {
			port = ""
		}
	}
	formattedHost := host
	if strings.Contains(host, ":") {
		formattedHost = "[" + host + "]"
	}
	if port != "" {
		formattedHost += ":" + port
	}
	return scheme + "://" + formattedHost, nil
}

func validHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if host == "" || len(host) > 253 || strings.ContainsAny(host, " /\\%") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-') {
				return false
			}
		}
	}
	return true
}

func validIdentifier(value string) bool {
	return len(value) <= maxIdentifier && identifierPattern.MatchString(value)
}

func validFieldName(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && len(value) <= maxIdentifier && !strings.ContainsAny(value, "\r\n\x00")
}

func validEnvironmentName(value string) bool {
	if value == "" || !(value[0] == '_' || value[0] >= 'A' && value[0] <= 'Z' || value[0] >= 'a' && value[0] <= 'z') {
		return false
	}
	for _, char := range value[1:] {
		if !(char == '_' || char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z' || char >= '0' && char <= '9') {
			return false
		}
	}
	return true
}

func actorReferences(auth Auth) []string {
	switch strings.ToLower(strings.TrimSpace(auth.Type)) {
	case "bearer-env":
		return []string{auth.TokenEnv}
	case "cookie-env":
		return []string{auth.CookieEnv}
	case "form-env":
		return []string{auth.UsernameEnv, auth.PasswordEnv}
	default:
		return nil
	}
}

func hasAny(values ...string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}
