package audit

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	postgresProtocolVersion30 = uint32(196608)
	postgresStartupMaxBytes   = 512
	postgresResponseMaxBytes  = 1 << 20
)

type postgresStartupObservation struct {
	Status               string `json:"status"`
	AuthenticationMethod string `json:"authentication_method,omitempty"`
	ServerVersion        string `json:"server_version,omitempty"`
	TransportTLS         bool   `json:"transport_tls"`
	ErrorCode            string `json:"error_code,omitempty"`
	Error                string `json:"error,omitempty"`
}

// buildPostgresStartupMessage sends only the requested role/database identity
// and fixed protocol parameters. The caller never supplies a password here.
func buildPostgresStartupMessage(user, database string) ([]byte, error) {
	if !validPostgresStartupValue(user) || !validPostgresStartupValue(database) {
		return nil, fmt.Errorf("PostgreSQL startup probe requires explicit, valid user and database values")
	}
	parameters := []string{
		"user", user,
		"database", database,
		"application_name", "penta-read-only-audit",
		"client_encoding", "UTF8",
	}
	body := make([]byte, 4, postgresStartupMaxBytes)
	binary.BigEndian.PutUint32(body, postgresProtocolVersion30)
	for _, parameter := range parameters {
		body = append(body, parameter...)
		body = append(body, 0)
	}
	body = append(body, 0)
	message := make([]byte, 4, len(body)+4)
	message = append(message, body...)
	if len(message) > postgresStartupMaxBytes {
		return nil, fmt.Errorf("PostgreSQL startup probe identity exceeds the supported size")
	}
	binary.BigEndian.PutUint32(message[:4], uint32(len(message)))
	return message, nil
}

func validPostgresStartupValue(value string) bool {
	return value != "" && len(value) <= 63 && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// parsePostgresStartupResponse reads bounded backend messages and returns as
// soon as authentication is requested or the server rejects the startup.
// It never constructs or sends a password/SASL response.
func parsePostgresStartupResponse(reader io.Reader) (postgresStartupObservation, error) {
	var observation postgresStartupObservation
	for messages := 0; messages < 64; messages++ {
		var header [5]byte
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			return observation, fmt.Errorf("read PostgreSQL startup response")
		}
		length := binary.BigEndian.Uint32(header[1:])
		if length < 4 || length > postgresResponseMaxBytes {
			return observation, fmt.Errorf("PostgreSQL startup response frame is outside supported limits")
		}
		payload := make([]byte, int(length)-4)
		if _, err := io.ReadFull(reader, payload); err != nil {
			return observation, fmt.Errorf("read PostgreSQL startup response frame")
		}
		switch header[0] {
		case 'R':
			if len(payload) < 4 {
				return observation, fmt.Errorf("PostgreSQL authentication response is truncated")
			}
			code := int32(binary.BigEndian.Uint32(payload[:4]))
			observation.Status = "authentication_required"
			observation.AuthenticationMethod = postgresAuthenticationMethod(code, payload[4:])
			if code == 0 {
				observation.Status = "authentication_ok"
			}
			return observation, nil
		case 'E':
			observation.Status = "rejected"
			observation.ErrorCode, observation.Error = parsePostgresError(payload)
			return observation, nil
		case 'S':
			name, value, ok := parsePostgresParameterStatus(payload)
			if ok && name == "server_version" {
				observation.ServerVersion = boundedPostgresValue(value, 128)
			}
		case 'N', 'K', 'A', 'T', 'D', 'C', 'I', 'Z':
			// Notices, backend key data, parameter notifications, and other
			// bounded non-authentication frames are ignored until auth/fatal.
		default:
			return observation, fmt.Errorf("PostgreSQL startup response used an unexpected frame type")
		}
	}
	return observation, fmt.Errorf("PostgreSQL startup response exceeded the message limit")
}

func postgresAuthenticationMethod(code int32, payload []byte) string {
	switch code {
	case 0:
		return "trust"
	case 3:
		return "CleartextPassword"
	case 5:
		return "MD5"
	case 7:
		return "GSSAPI"
	case 8:
		return "SSPI"
	case 9:
		return "GSSAPI continuation"
	case 10:
		mechanisms := strings.Split(strings.TrimRight(string(payload), "\x00"), "\x00")
		allowed := make([]string, 0, len(mechanisms))
		for _, mechanism := range mechanisms {
			if mechanism == "SCRAM-SHA-256" || mechanism == "SCRAM-SHA-256-PLUS" {
				allowed = append(allowed, mechanism)
			}
		}
		if len(allowed) > 0 {
			return "SASL (" + strings.Join(allowed, ", ") + ")"
		}
		return "SASL"
	default:
		return fmt.Sprintf("authentication code %d", code)
	}
}

func parsePostgresParameterStatus(payload []byte) (string, string, bool) {
	name, remainder, ok := strings.Cut(string(payload), "\x00")
	if !ok {
		return "", "", false
	}
	value, _, ok := strings.Cut(remainder, "\x00")
	if !ok || name == "" || !utf8.ValidString(value) {
		return "", "", false
	}
	return name, value, true
}

func parsePostgresError(payload []byte) (string, string) {
	fields := make(map[byte]string)
	for len(payload) > 1 && payload[0] != 0 {
		field := payload[0]
		payload = payload[1:]
		value, remainder, ok := strings.Cut(string(payload), "\x00")
		if !ok {
			break
		}
		fields[field] = value
		payload = []byte(remainder)
	}
	code := fields['C']
	if len(code) != 5 || !isSQLState(code) {
		code = ""
	}
	message := strings.ToLower(fields['M'])
	switch {
	case strings.Contains(message, "no pg_hba.conf entry"):
		return code, "no pg_hba.conf entry for the requested connection"
	case strings.Contains(message, "password authentication failed"):
		return code, "server rejected the requested role; no password was sent"
	case strings.Contains(message, "database") && strings.Contains(message, "does not exist"):
		return code, "requested database is unavailable"
	case strings.Contains(message, "role") && strings.Contains(message, "does not exist"):
		return code, "requested role is unavailable"
	case message == "":
		return code, "server rejected the PostgreSQL startup request"
	default:
		return code, "server rejected the PostgreSQL startup request"
	}
}

func isSQLState(value string) bool {
	for _, char := range value {
		if !(char >= '0' && char <= '9' || char >= 'A' && char <= 'Z') {
			return false
		}
	}
	return true
}

func boundedPostgresValue(value string, max int) string {
	if len(value) > max {
		value = value[:max]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, value)
}
