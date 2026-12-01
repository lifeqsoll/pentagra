package mysql

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
)

const (
	maxMySQLPacketBytes           = 64 << 10
	clientProtocol41       uint32 = 0x00000200
	clientSSL              uint32 = 0x00000800
	clientSecureConnection uint32 = 0x00008000
	clientPluginAuth       uint32 = 0x00080000
)

var (
	mySQLVersionPattern = regexp.MustCompile(`^[0-9][A-Za-z0-9.+_-]{0,63}$`)
	mySQLPluginPattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
)

type greeting struct {
	Version       string
	AuthPlugin    string
	TLSAdvertised bool
	capabilities  uint32
}

type loginStatus string

const (
	loginAnonymousAccepted       loginStatus = "anonymous_connection_accepted"
	loginAuthenticationRequired  loginStatus = "authentication_required"
	loginAuthenticationChallenge loginStatus = "authentication_challenge"
	loginServerRejected          loginStatus = "server_rejected"
	loginIndeterminate           loginStatus = "indeterminate"
)

func parseGreeting(payload []byte) (greeting, error) {
	if len(payload) == 0 || len(payload) > maxMySQLPacketBytes || payload[0] != 10 {
		return greeting{}, errors.New("invalid MySQL protocol greeting")
	}
	offset := 1
	version, next, ok := readCString(payload, offset, 128)
	if !ok || !mySQLVersionPattern.MatchString(version) {
		return greeting{}, errors.New("invalid MySQL server version field")
	}
	offset = next
	if !hasBytes(payload, offset, 4+8+1+2) {
		return greeting{}, errors.New("truncated MySQL protocol greeting")
	}
	offset += 4 + 8 + 1
	capabilities := uint32(binary.LittleEndian.Uint16(payload[offset : offset+2]))
	offset += 2
	if capabilities&clientProtocol41 == 0 {
		return greeting{}, errors.New("MySQL server does not support protocol 4.1")
	}
	if !hasBytes(payload, offset, 1+2+2) {
		return greeting{}, errors.New("truncated MySQL capability fields")
	}
	offset++    // character set
	offset += 2 // status flags
	capabilities |= uint32(binary.LittleEndian.Uint16(payload[offset:offset+2])) << 16
	offset += 2
	if !hasBytes(payload, offset, 1+10) {
		return greeting{}, errors.New("truncated MySQL authentication metadata")
	}
	authPluginDataLength := int(payload[offset])
	offset += 1 + 10
	if capabilities&clientSecureConnection != 0 {
		secondPartLength := 13
		if authPluginDataLength > 8 && authPluginDataLength-8 > secondPartLength {
			secondPartLength = authPluginDataLength - 8
		}
		if secondPartLength > 32 || !hasBytes(payload, offset, secondPartLength) {
			return greeting{}, errors.New("invalid MySQL authentication challenge length")
		}
		offset += secondPartLength
	}
	result := greeting{Version: version, TLSAdvertised: capabilities&clientSSL != 0, capabilities: capabilities}
	if capabilities&clientPluginAuth != 0 {
		plugin, _, ok := readCString(payload, offset, 65)
		if !ok || !mySQLPluginPattern.MatchString(plugin) {
			return greeting{}, errors.New("invalid MySQL authentication plugin name")
		}
		result.AuthPlugin = plugin
	}
	return result, nil
}

func buildSSLRequest(serverCapabilities uint32) ([]byte, error) {
	if serverCapabilities&clientProtocol41 == 0 || serverCapabilities&clientSSL == 0 {
		return nil, errors.New("MySQL server did not advertise TLS with protocol 4.1")
	}
	capabilities := clientProtocol41 | clientSecureConnection | clientSSL
	if serverCapabilities&clientPluginAuth != 0 {
		capabilities |= clientPluginAuth
	}
	payload := make([]byte, 32)
	binary.LittleEndian.PutUint32(payload[:4], capabilities)
	binary.LittleEndian.PutUint32(payload[4:8], 1<<20)
	payload[8] = 45
	return payload, nil
}

func buildHandshakeResponse(serverCapabilities uint32, useTLS bool, plugin string) ([]byte, error) {
	if serverCapabilities&clientProtocol41 == 0 || serverCapabilities&clientSecureConnection == 0 {
		return nil, errors.New("MySQL server lacks required protocol capabilities")
	}
	capabilities := clientProtocol41 | clientSecureConnection
	if useTLS {
		if serverCapabilities&clientSSL == 0 {
			return nil, errors.New("TLS was selected but not advertised by the server")
		}
		capabilities |= clientSSL
	}
	if serverCapabilities&clientPluginAuth != 0 {
		if !mySQLPluginPattern.MatchString(plugin) {
			return nil, errors.New("MySQL authentication plugin is not safe to echo")
		}
		capabilities |= clientPluginAuth
	}
	payload := make([]byte, 32, 32+1+1+len(plugin)+1)
	binary.LittleEndian.PutUint32(payload[:4], capabilities)
	binary.LittleEndian.PutUint32(payload[4:8], 1<<20)
	payload[8] = 45
	// Bytes 9..31 are the required zero-filled reserved area.
	payload = append(payload, 0) // empty username; no account is guessed
	payload = append(payload, 0) // zero-length authentication response; no password
	if capabilities&clientPluginAuth != 0 {
		payload = append(payload, plugin...)
		payload = append(payload, 0)
	}
	return payload, nil
}

func classifyLoginReply(payload []byte) loginStatus {
	if len(payload) == 0 {
		return loginIndeterminate
	}
	switch payload[0] {
	case 0x00:
		if len(payload) < 7 {
			return loginIndeterminate
		}
		affectedRows, offset, ok := readLengthEncodedInteger(payload, 1)
		if !ok {
			return loginIndeterminate
		}
		lastInsertID, offset, ok := readLengthEncodedInteger(payload, offset)
		if !ok || affectedRows != 0 || lastInsertID != 0 || !hasBytes(payload, offset, 4) {
			return loginIndeterminate
		}
		return loginAnonymousAccepted
	case 0xfe, 0x01:
		if len(payload) < 2 {
			return loginIndeterminate
		}
		return loginAuthenticationChallenge
	case 0xff:
		if len(payload) < 9 || payload[3] != '#' {
			return loginIndeterminate
		}
		code := binary.LittleEndian.Uint16(payload[1:3])
		if code == 1045 || code == 1698 {
			return loginAuthenticationRequired
		}
		return loginServerRejected
	default:
		return loginIndeterminate
	}
}

func safeAuthPlugin(plugin string) string {
	switch plugin {
	case "mysql_native_password", "caching_sha2_password", "sha256_password", "mysql_clear_password", "mysql_old_password", "dialog", "client_ed25519", "auth_gssapi_client", "authentication_kerberos_client", "authentication_ldap_sasl_client", "authentication_ldap_simple_client", "authentication_pam_client", "authentication_windows_client":
		return plugin
	case "":
		return ""
	default:
		return "other"
	}
}

func readLengthEncodedInteger(data []byte, offset int) (uint64, int, bool) {
	if !hasBytes(data, offset, 1) {
		return 0, offset, false
	}
	prefix := data[offset]
	switch {
	case prefix < 0xfb:
		return uint64(prefix), offset + 1, true
	case prefix == 0xfc:
		if !hasBytes(data, offset+1, 2) {
			return 0, offset, false
		}
		return uint64(binary.LittleEndian.Uint16(data[offset+1 : offset+3])), offset + 3, true
	case prefix == 0xfd:
		if !hasBytes(data, offset+1, 3) {
			return 0, offset, false
		}
		value := uint64(data[offset+1]) | uint64(data[offset+2])<<8 | uint64(data[offset+3])<<16
		return value, offset + 4, true
	case prefix == 0xfe:
		if !hasBytes(data, offset+1, 8) {
			return 0, offset, false
		}
		return binary.LittleEndian.Uint64(data[offset+1 : offset+9]), offset + 9, true
	default:
		return 0, offset, false
	}
}

func readCString(data []byte, offset, maxLength int) (string, int, bool) {
	if offset < 0 || offset >= len(data) || maxLength < 1 {
		return "", offset, false
	}
	limit := min(len(data), offset+maxLength)
	for index := offset; index < limit; index++ {
		if data[index] == 0 {
			return string(data[offset:index]), index + 1, true
		}
	}
	return "", offset, false
}

func hasBytes(data []byte, offset, length int) bool {
	return offset >= 0 && length >= 0 && offset <= len(data) && length <= len(data)-offset
}

func readPacket(reader io.Reader) ([]byte, byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, 0, fmt.Errorf("read MySQL packet header: %w", err)
	}
	length := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	if length < 1 || length > maxMySQLPacketBytes {
		return nil, header[3], errors.New("MySQL packet exceeds the allowed size")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return nil, header[3], fmt.Errorf("read MySQL packet payload: %w", err)
	}
	return payload, header[3], nil
}

func writePacket(writer io.Writer, payload []byte, sequence byte) error {
	if len(payload) < 1 || len(payload) > maxMySQLPacketBytes || len(payload) >= 1<<24 {
		return errors.New("MySQL packet is empty or exceeds the allowed size")
	}
	packet := make([]byte, len(payload)+4)
	packet[0] = byte(len(payload))
	packet[1] = byte(len(payload) >> 8)
	packet[2] = byte(len(payload) >> 16)
	packet[3] = sequence
	copy(packet[4:], payload)
	for len(packet) > 0 {
		written, err := writer.Write(packet)
		if err != nil {
			return fmt.Errorf("write MySQL packet: %w", err)
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		packet = packet[written:]
	}
	return nil
}
