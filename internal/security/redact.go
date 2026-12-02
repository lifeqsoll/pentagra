package security

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

const redacted = "[REDACTED]"

// EscapeTerminalControls renders terminal control runes as visible escape
// notation before text is written to an interactive terminal.
func EscapeTerminalControls(value string) string {
	if value == "" {
		return value
	}
	var out strings.Builder
	for _, char := range value {
		if unicode.IsControl(char) {
			fmt.Fprintf(&out, "\\u%04X", char)
			continue
		}
		out.WriteRune(char)
	}
	return out.String()
}

var (
	privateKeyBlockRE  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	urlRE              = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]{1,15}://[^\s"'<>]+`)
	cookieHeaderRE     = regexp.MustCompile(`(?im)\b(set-cookie|cookie)\s*:\s*[^\r\n]*`)
	credentialRE       = regexp.MustCompile(`(?i)(["']?(?:password|passwd|passphrase|secret|token|api_token|access_token|refresh_token|api_key|apikey|client_id|clientid|client_secret|private_key|privatekey|uuid|credentials|credential|subscription_url|subscription|authorization|auth_token|cookie|set[-_.]?cookie|session(?:[-_.]?(?:id|token))?|sid)["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|Basic\s+[A-Za-z0-9+/]+=*|[^,;\s}&]+)`)
	bearerRE           = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/-]+=*`)
	jwtRE              = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\b`)
	uuidRE             = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}\b`)
	subscriptionPathRE = regexp.MustCompile(`(?i)(?:^|/)(?:sub|subs|subscription|subscriptions|subscribe|sub\.php|get\.php)(?:/|$|\.)`)
)

var sensitiveMapKeys = map[string]struct{}{
	"password": {}, "passwd": {}, "passphrase": {}, "secret": {}, "token": {},
	"accesstoken": {}, "refreshtoken": {}, "apikey": {}, "clientid": {},
	"clientsecret": {}, "privatekey": {}, "uuid": {}, "credentials": {},
	"credential": {}, "subscription": {}, "subscriptionurl": {}, "authorization": {},
	"auth": {}, "authtoken": {}, "cookie": {}, "setcookie": {}, "session": {},
	"sessionid": {}, "sessiontoken": {}, "sid": {},
}

// Redact removes common credential forms from text before logging, persistence,
// reporting, or export. It does not attempt to infer or classify other data.
func Redact(value string) string {
	if value == "" {
		return value
	}
	lower := strings.ToLower(value)
	if strings.Contains(value, "-----BEGIN ") {
		value = privateKeyBlockRE.ReplaceAllString(value, "[REDACTED PRIVATE KEY]")
	}
	if strings.Contains(lower, "cookie") {
		value = cookieHeaderRE.ReplaceAllString(value, "$1: "+redacted)
	}
	if strings.Contains(value, "://") {
		value = urlRE.ReplaceAllStringFunc(value, redactURL)
	}
	if strings.Contains(lower, "bearer") {
		value = bearerRE.ReplaceAllString(value, "Bearer "+redacted)
	}
	if strings.Contains(value, "eyJ") {
		value = jwtRE.ReplaceAllString(value, redacted)
	}
	if hasCredentialFieldHint(lower) {
		value = redactCredentialFields(value)
	}
	if len(value) >= 36 && strings.Contains(value, "-") {
		value = uuidRE.ReplaceAllString(value, redacted)
	}
	return value
}

// RedactMap returns a recursively copied map with secret-shaped keys and values
// redacted. The input map and nested slices are left unchanged.
func RedactMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	result := make(map[string]any, len(input))
	for key, value := range input {
		if isSensitiveKey(key) {
			result[key] = redacted
			continue
		}
		result[key] = redactValue(value)
	}
	return result
}

func redactValue(value any) any {
	switch typed := value.(type) {
	case string:
		return Redact(typed)
	case []byte:
		return []byte(Redact(string(typed)))
	case []string:
		result := make([]string, len(typed))
		for i, item := range typed {
			result[i] = Redact(item)
		}
		return result
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = redactValue(item)
		}
		return result
	case map[string]any:
		return RedactMap(typed)
	case map[string]string:
		result := make(map[string]string, len(typed))
		for key, item := range typed {
			if isSensitiveKey(key) {
				result[key] = redacted
			} else {
				result[key] = Redact(item)
			}
		}
		return result
	default:
		return value
	}
}

func isSensitiveKey(key string) bool {
	normalized := strings.ToLower(key)
	normalized = strings.NewReplacer("_", "", "-", "", ".", "").Replace(normalized)
	if _, ok := sensitiveMapKeys[normalized]; ok {
		return true
	}
	for _, suffix := range []string{"password", "passwd", "passphrase", "secret", "token", "apikey", "clientid", "privatekey", "credential", "uuid", "cookie", "session", "sid"} {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

func redactCredentialFields(value string) string {
	return credentialRE.ReplaceAllStringFunc(value, func(match string) string {
		indices := credentialRE.FindStringSubmatchIndex(match)
		if len(indices) < 4 {
			return redacted
		}
		prefix := match[:indices[3]]
		secret := match[indices[3]:indices[1]]
		if len(secret) > 0 && (secret[0] == '"' || secret[0] == '\'') {
			quote := string(secret[0])
			return prefix + quote + redacted + quote
		}
		return prefix + redacted
	})
}

func hasCredentialFieldHint(lower string) bool {
	for _, hint := range []string{
		"password", "passwd", "passphrase", "secret", "token", "api", "client", "private",
		"uuid", "credential", "subscription", "authorization", "cookie", "session", "sid",
	} {
		if strings.Contains(lower, hint) {
			return true
		}
	}
	return false
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	if subscriptionPathRE.MatchString(u.Path) {
		return "[REDACTED SUBSCRIPTION URL]"
	}
	if u.User != nil {
		u.User = url.User(redacted)
	}
	query := u.Query()
	changed := false
	for key, values := range query {
		if isSensitiveKey(key) {
			query[key] = []string{"REDACTED"}
			changed = true
			continue
		}
		for _, value := range values {
			if uuidRE.MatchString(value) {
				query[key] = []string{"REDACTED"}
				changed = true
				break
			}
		}
	}
	if changed {
		u.RawQuery = query.Encode()
	}
	return u.String()
}
