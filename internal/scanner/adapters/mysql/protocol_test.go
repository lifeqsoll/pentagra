package mysql

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

const (
	testClientProtocol41       = uint32(0x00000200)
	testClientSSL              = uint32(0x00000800)
	testClientSecureConnection = uint32(0x00008000)
	testClientPluginAuth       = uint32(0x00080000)
)

func mysqlGreetingFixture(version, plugin string, capabilities uint32, challenge string) []byte {
	payload := []byte{10}
	payload = append(payload, version...)
	payload = append(payload, 0)
	payload = append(payload, 1, 2, 3, 4)
	part1 := challenge
	if len(part1) > 8 {
		part1 = part1[:8]
	}
	payload = append(payload, []byte(part1)...)
	for len(part1) < 8 {
		payload = append(payload, 0)
		part1 += "\x00"
	}
	payload = append(payload, 0)
	low := uint16(capabilities)
	payload = binary.LittleEndian.AppendUint16(payload, low)
	payload = append(payload, 45)
	payload = binary.LittleEndian.AppendUint16(payload, 2)
	payload = binary.LittleEndian.AppendUint16(payload, uint16(capabilities>>16))
	payload = append(payload, 21)
	payload = append(payload, make([]byte, 10)...)
	payload = append(payload, []byte("secret-chlng")...)
	payload = append(payload, 0)
	payload = append(payload, plugin...)
	payload = append(payload, 0)
	return payload
}

func TestParseGreetingExtractsSafeServerMetadata(t *testing.T) {
	challenge := "challenge-secret"
	payload := mysqlGreetingFixture("5.5.5-10.11.8-MariaDB", "mysql_native_password", testClientProtocol41|testClientSSL|testClientSecureConnection|testClientPluginAuth, challenge)
	greeting, err := parseGreeting(payload)
	if err != nil {
		t.Fatalf("parseGreeting() error = %v", err)
	}
	if greeting.Version != "5.5.5-10.11.8-MariaDB" || greeting.AuthPlugin != "mysql_native_password" || !greeting.TLSAdvertised {
		t.Fatalf("parseGreeting() = %#v", greeting)
	}
	encoded, err := json.Marshal(greeting)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), challenge) || strings.Contains(string(encoded), "secret-chlng") {
		t.Fatalf("authentication challenge leaked into normalized metadata: %s", encoded)
	}
}

func TestParseGreetingRejectsMalformedAndOversizedPackets(t *testing.T) {
	valid := mysqlGreetingFixture("8.0.36", "caching_sha2_password", testClientProtocol41|testClientSecureConnection|testClientPluginAuth, "challenge")
	for _, test := range []struct {
		name    string
		payload []byte
	}{
		{name: "empty", payload: nil},
		{name: "truncated", payload: valid[:len(valid)-12]},
		{name: "missing protocol terminator", payload: []byte{10, 'x'}},
		{name: "oversized", payload: make([]byte, maxMySQLPacketBytes+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if parsed, err := parseGreeting(test.payload); err == nil {
				t.Fatalf("parseGreeting() accepted malformed or oversized payload: %#v payload=%x", parsed, test.payload)
			}
		})
	}
}

func TestUnknownAuthenticationPluginIsNotPersistedVerbatim(t *testing.T) {
	secretLikePlugin := "user_secret_token_123456789"
	parsed, err := parseGreeting(mysqlGreetingFixture("8.0.36", secretLikePlugin, testClientProtocol41|testClientSecureConnection|testClientPluginAuth, "challenge"))
	if err != nil {
		t.Fatalf("parseGreeting() rejected syntactically valid unknown plugin: %v", err)
	}
	if got := safeAuthPlugin(parsed.AuthPlugin); got != "other" {
		t.Fatalf("safeAuthPlugin(%q) = %q, want other", parsed.AuthPlugin, got)
	}
	if got := safeAuthPlugin("caching_sha2_password"); got != "caching_sha2_password" {
		t.Fatalf("known plugin = %q, want exact allowlisted label", got)
	}
}

func TestHandshakeRequestsUseOnlyEmptyUserAndEmptyAuthentication(t *testing.T) {
	capabilities := testClientProtocol41 | testClientSSL | testClientSecureConnection | testClientPluginAuth
	sslRequest, err := buildSSLRequest(capabilities)
	if err != nil {
		t.Fatalf("buildSSLRequest() error = %v", err)
	}
	if len(sslRequest) != 32 || binary.LittleEndian.Uint32(sslRequest[:4])&testClientSSL == 0 {
		t.Fatalf("SSLRequest has invalid size or lacks CLIENT_SSL: %x", sslRequest)
	}
	response, err := buildHandshakeResponse(capabilities, true, "mysql_native_password")
	if err != nil {
		t.Fatalf("buildHandshakeResponse() error = %v", err)
	}
	if len(response) < 35 || response[32] != 0 || response[33] != 0 {
		t.Fatalf("handshake response must contain an empty user and zero-length auth response: %x", response)
	}
	if got := string(response[34 : len(response)-1]); got != "mysql_native_password" || response[len(response)-1] != 0 {
		t.Fatalf("unexpected authentication plugin field: %x", response[34:])
	}
	if strings.Contains(string(response), "challenge-secret") || strings.Contains(string(response), "secret-chlng") {
		t.Fatalf("handshake response unexpectedly contains authentication challenge material: %x", response)
	}
}

func TestClassifyLoginReplyUsesOnlyPacketCategoryAndErrorCode(t *testing.T) {
	for _, test := range []struct {
		name   string
		packet []byte
		want   loginStatus
		leak   string
	}{
		{name: "accepted", packet: []byte{0x00, 0, 0, 2, 0, 0, 0}, want: loginAnonymousAccepted},
		{name: "truncated OK", packet: []byte{0x00}, want: loginIndeterminate},
		{name: "access denied", packet: append([]byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, []byte("secret server detail")...), want: loginAuthenticationRequired, leak: "secret server detail"},
		{name: "host policy denied", packet: []byte{0xff, 0x72, 0x04, '#', '2', '8', '0', '0', '0'}, want: loginServerRejected},
		{name: "truncated ERR", packet: []byte{0xff, 0x15, 0x04}, want: loginIndeterminate},
		{name: "auth switch", packet: []byte{0xfe, 'p', 'l', 'u', 'g', 'i', 'n', 0}, want: loginAuthenticationChallenge},
		{name: "malformed", packet: nil, want: loginIndeterminate},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyLoginReply(test.packet); got != test.want {
				t.Fatalf("classifyLoginReply() = %q; want %q", got, test.want)
			}
			if test.leak != "" && strings.Contains(strings.ToLower(string(test.packet)), test.leak) {
				// The raw test packet intentionally contains a message; the production
				// classifier returns only the enum and never copies the message.
				if got := string([]byte(classifyLoginReply(test.packet))); strings.Contains(got, test.leak) {
					t.Fatalf("server error text leaked through classification: %s", got)
				}
			}
		})
	}
}

func TestMySQLPacketFramingChecksSequenceAndBounds(t *testing.T) {
	var buffer bytes.Buffer
	payload := []byte{10, '8', '.', '0', 0}
	if err := writePacket(&buffer, payload, 3); err != nil {
		t.Fatalf("writePacket() error = %v", err)
	}
	gotPayload, sequence, err := readPacket(&buffer)
	if err != nil {
		t.Fatalf("readPacket() error = %v", err)
	}
	if sequence != 3 || !bytes.Equal(gotPayload, payload) {
		t.Fatalf("readPacket() = %x/%d; want %x/3", gotPayload, sequence, payload)
	}
	oversized := []byte{0x01, 0x00, 0x01, 0}
	if _, _, err := readPacket(bytes.NewReader(oversized)); err == nil {
		t.Fatal("readPacket() accepted a packet above the output bound")
	}
}
