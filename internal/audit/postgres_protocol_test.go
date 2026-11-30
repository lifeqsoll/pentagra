package audit

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func TestBuildPostgresStartupMessageContainsOnlyExplicitIdentity(t *testing.T) {
	message, err := buildPostgresStartupMessage("audit_reader", "inventory")
	if err != nil {
		t.Fatal(err)
	}
	if got := binary.BigEndian.Uint32(message[:4]); got != uint32(len(message)) {
		t.Fatalf("startup length = %d, want %d", got, len(message))
	}
	if version := binary.BigEndian.Uint32(message[4:8]); version != 196608 {
		t.Fatalf("protocol version = %d, want 3.0", version)
	}
	for _, want := range []string{"user\x00audit_reader\x00", "database\x00inventory\x00", "application_name\x00penta-read-only-audit\x00"} {
		if !bytes.Contains(message, []byte(want)) {
			t.Errorf("startup message missing %q: %q", want, message)
		}
	}
	for _, forbidden := range []string{"password", "secret", "token"} {
		if strings.Contains(strings.ToLower(string(message)), forbidden) {
			t.Fatalf("startup message contains forbidden credential field %q: %q", forbidden, message)
		}
	}
}

func TestBuildPostgresStartupMessageRejectsInvalidIdentity(t *testing.T) {
	for _, pair := range [][2]string{{"", "inventory"}, {"reader\x00x", "inventory"}, {strings.Repeat("u", 64), "inventory"}, {"reader", ""}} {
		if _, err := buildPostgresStartupMessage(pair[0], pair[1]); err == nil {
			t.Errorf("buildPostgresStartupMessage(%q, %q) accepted invalid identity", pair[0], pair[1])
		}
	}
}

func TestParsePostgresStartupResponseStopsAtFirstAuthenticationMessage(t *testing.T) {
	input := append(pgFrame('S', append([]byte("server_version\x0016.2\x00"), nil...)), pgFrame('R', append(pgInt32(10), []byte("SCRAM-SHA-256\x00SCRAM-SHA-256-PLUS\x00\x00")...))...)
	observation, err := parsePostgresStartupResponse(bytes.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if observation.Status != "authentication_required" || observation.AuthenticationMethod != "SASL (SCRAM-SHA-256, SCRAM-SHA-256-PLUS)" || observation.ServerVersion != "16.2" {
		t.Fatalf("startup observation = %#v", observation)
	}
}

func TestParsePostgresStartupResponseClassifiesAuthMethods(t *testing.T) {
	cases := []struct {
		name string
		code int32
		want string
	}{
		{name: "trust", code: 0, want: "trust"},
		{name: "cleartext", code: 3, want: "CleartextPassword"},
		{name: "md5", code: 5, want: "MD5"},
		{name: "gss", code: 7, want: "GSSAPI"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observation, err := parsePostgresStartupResponse(bytes.NewReader(pgFrame('R', pgInt32(tc.code))))
			if err != nil || observation.AuthenticationMethod != tc.want {
				t.Fatalf("observation/error = %#v/%v, want auth %q", observation, err, tc.want)
			}
		})
	}
	t.Run("scram", func(t *testing.T) {
		payload := append(pgInt32(10), []byte("SCRAM-SHA-256\x00\x00")...)
		observation, err := parsePostgresStartupResponse(bytes.NewReader(pgFrame('R', payload)))
		if err != nil || observation.AuthenticationMethod != "SASL (SCRAM-SHA-256)" {
			t.Fatalf("observation/error = %#v/%v", observation, err)
		}
	})
}

func TestParsePostgresStartupResponseSanitizesFatalError(t *testing.T) {
	payload := append([]byte("S"), []byte("FATAL\x00")...)
	payload = append(payload, []byte("C28000\x00")...)
	payload = append(payload, []byte("Mno pg_hba.conf entry for host \"203.0.113.4\", user \"audit_reader\", database \"inventory\" password=hunter2\x00")...)
	payload = append(payload, 0)
	observation, err := parsePostgresStartupResponse(bytes.NewReader(pgFrame('E', payload)))
	if err != nil {
		t.Fatal(err)
	}
	if observation.Status != "rejected" || observation.ErrorCode != "28000" || !strings.Contains(observation.Error, "no pg_hba.conf entry") {
		t.Fatalf("sanitized error observation = %#v", observation)
	}
	for _, forbidden := range []string{"203.0.113.4", "audit_reader", "inventory", "hunter2"} {
		if strings.Contains(observation.Error, forbidden) {
			t.Fatalf("FATAL detail %q leaked in %q", forbidden, observation.Error)
		}
	}
}

func TestParsePostgresStartupResponseRejectsOversizedFrame(t *testing.T) {
	input := []byte{'R', 0x7f, 0xff, 0xff, 0xff}
	if _, err := parsePostgresStartupResponse(bytes.NewReader(input)); err == nil {
		t.Fatal("oversized response frame was accepted")
	}
}

func pgFrame(kind byte, payload []byte) []byte {
	frame := make([]byte, 5+len(payload))
	frame[0] = kind
	binary.BigEndian.PutUint32(frame[1:5], uint32(4+len(payload)))
	copy(frame[5:], payload)
	return frame
}

func pgInt32(value int32) []byte {
	output := make([]byte, 4)
	binary.BigEndian.PutUint32(output, uint32(value))
	return output
}
