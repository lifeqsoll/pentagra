package mongodb

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"penta/internal/report"
)

func TestBuildHelloOPMSGContainsOnlyHelloAndAdminNamespace(t *testing.T) {
	message, err := buildHelloMessage(41)
	if err != nil {
		t.Fatalf("buildHelloMessage(): %v", err)
	}
	requestID, document := parseClientMessage(t, message)
	if requestID != 41 {
		t.Fatalf("hello request id = %d, want 41", requestID)
	}
	if value := document.Lookup("hello"); value.Type != bson.TypeInt32 || value.Int32() != 1 {
		t.Fatalf("hello command = %#v, want integer 1", value)
	}
	if value := document.Lookup("$db"); value.Type != bson.TypeString || value.StringValue() != "admin" {
		t.Fatalf("hello database = %#v, want admin", value)
	}
	fields, err := document.Elements()
	if err != nil || len(fields) != 2 {
		t.Fatalf("hello request has %d fields, error=%v; want only hello and $db", len(fields), err)
	}
}

func TestBuildListDatabasesOPMSGRequestsNamesOnlyAndAuthorizedDatabases(t *testing.T) {
	message, err := buildListDatabasesMessage(42)
	if err != nil {
		t.Fatalf("buildListDatabasesMessage(): %v", err)
	}
	requestID, document := parseClientMessage(t, message)
	if requestID != 42 {
		t.Fatalf("listDatabases request id = %d, want 42", requestID)
	}
	if value := document.Lookup("listDatabases"); value.Type != bson.TypeInt32 || value.Int32() != 1 {
		t.Fatalf("listDatabases command = %#v, want integer 1", value)
	}
	for _, field := range []string{"nameOnly", "authorizedDatabases"} {
		value := document.Lookup(field)
		if value.Type != bson.TypeBoolean || !value.Boolean() {
			t.Fatalf("%s = %#v, want true", field, value)
		}
	}
	if value := document.Lookup("$db"); value.Type != bson.TypeString || value.StringValue() != "admin" {
		t.Fatalf("listDatabases namespace = %#v, want admin", value)
	}
	fields, err := document.Elements()
	if err != nil || len(fields) != 4 {
		t.Fatalf("listDatabases request has %d fields, error=%v; want only four fixed fields", len(fields), err)
	}
}

func TestReadOPMSGFrameRejectsMalformedAndMismatchedResponses(t *testing.T) {
	valid, err := bson.Marshal(bson.D{{Key: "ok", Value: float64(1)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		frame []byte
		want  string
	}{
		{name: "wrong opcode", frame: responseFrame(70, 41, 2012, valid), want: "opcode"},
		{name: "wrong response id", frame: responseFrame(70, 99, opMsgOpcode, valid), want: "response"},
		{name: "short length", frame: responseFrame(70, 41, opMsgOpcode, valid)[:3], want: "length"},
		{name: "malformed bson", frame: responseFrame(70, 41, opMsgOpcode, []byte{5, 0, 0, 0, 1}), want: "BSON"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, readErr := readOPMSGFrame(bytes.NewReader(test.frame), 41)
			if readErr == nil || !strings.Contains(strings.ToLower(readErr.Error()), strings.ToLower(test.want)) {
				t.Fatalf("readOPMSGFrame() error = %v, want %q", readErr, test.want)
			}
		})
	}

	oversized := make([]byte, 4)
	binary.LittleEndian.PutUint32(oversized, maxMongoMessageBytes+1)
	if _, _, err := readOPMSGFrame(bytes.NewReader(oversized), 41); err == nil || !strings.Contains(strings.ToLower(err.Error()), "length") {
		t.Fatalf("oversized message error = %v, want bounded-length rejection", err)
	}
}

func TestParseHelloResponseRetainsOnlyAllowlistedScalarMetadata(t *testing.T) {
	document := mustMongoDocument(t, bson.D{
		{Key: "ok", Value: float64(1)},
		{Key: "minWireVersion", Value: int32(0)},
		{Key: "maxWireVersion", Value: int32(25)},
		{Key: "isWritablePrimary", Value: true},
		{Key: "setName", Value: "secret-replica-name"},
		{Key: "hosts", Value: bson.A{"secret-node.internal:27017"}},
		{Key: "saslSupportedMechs", Value: bson.A{"SCRAM-SHA-256"}},
	})
	metadata, err := parseHelloResponse(document)
	if err != nil {
		t.Fatalf("parseHelloResponse(): %v", err)
	}
	if metadata.MinWireVersion != 0 || metadata.MaxWireVersion != 25 || metadata.Role != "primary" {
		t.Fatalf("normalized hello metadata = %#v", metadata)
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-replica-name", "secret-node.internal", "SCRAM-SHA-256"} {
		if bytes.Contains(encoded, []byte(secret)) {
			t.Fatalf("hello topology/auth metadata was retained: %s", encoded)
		}
	}
}

func TestParseListDatabasesCountsAndDiscardsNames(t *testing.T) {
	document := mustMongoDocument(t, bson.D{
		{Key: "ok", Value: float64(1)},
		{Key: "databases", Value: bson.A{
			bson.D{{Key: "name", Value: "secret-customer-db"}},
			bson.D{{Key: "name", Value: "secret-billing-db"}},
		}},
	})
	listing, err := parseListDatabasesResponse(document)
	if err != nil {
		t.Fatalf("parseListDatabasesResponse(): %v", err)
	}
	if listing.Count != 2 || listing.Status != listingAccepted {
		t.Fatalf("database listing = %#v, want accepted with count 2", listing)
	}
	encoded, err := json.Marshal(listing)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-customer-db", "secret-billing-db"} {
		if bytes.Contains(encoded, []byte(secret)) {
			t.Fatalf("database name was retained: %s", encoded)
		}
	}
}

func TestParseListDatabasesCategorizesAuthorizationFailureWithoutServerText(t *testing.T) {
	secret := "sensitive server error detail"
	document := mustMongoDocument(t, bson.D{
		{Key: "ok", Value: float64(0)},
		{Key: "code", Value: int32(13)},
		{Key: "codeName", Value: "Unauthorized"},
		{Key: "errmsg", Value: secret},
	})
	listing, err := parseListDatabasesResponse(document)
	if err != nil {
		t.Fatalf("parseListDatabasesResponse(): %v", err)
	}
	if listing.Status != listingAuthorizationDenied || listing.Count != 0 {
		t.Fatalf("authorization response = %#v", listing)
	}
	encoded, err := json.Marshal(listing)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(secret)) || bytes.Contains(encoded, []byte("Unauthorized")) {
		t.Fatalf("raw server error metadata leaked: %s", encoded)
	}
}

func TestParseMongoResponsesRejectsMissingRequiredFields(t *testing.T) {
	t.Run("hello without ok", func(t *testing.T) {
		document := mustMongoDocument(t, bson.D{{Key: "maxWireVersion", Value: int32(25)}})
		if _, err := parseHelloResponse(document); err == nil {
			t.Fatal("parseHelloResponse() accepted a document without ok")
		}
	})
	t.Run("listing without database array", func(t *testing.T) {
		document := mustMongoDocument(t, bson.D{{Key: "ok", Value: float64(1)}})
		if _, err := parseListDatabasesResponse(document); err == nil {
			t.Fatal("parseListDatabasesResponse() accepted a successful response without databases")
		}
	})
	t.Run("listing with empty database name", func(t *testing.T) {
		document := mustMongoDocument(t, bson.D{
			{Key: "ok", Value: float64(1)},
			{Key: "databases", Value: bson.A{bson.D{{Key: "name", Value: ""}}}},
		})
		if _, err := parseListDatabasesResponse(document); err == nil {
			t.Fatal("parseListDatabasesResponse() accepted an empty database name")
		}
	})
	t.Run("contradictory hello role", func(t *testing.T) {
		document := mustMongoDocument(t, bson.D{
			{Key: "ok", Value: float64(1)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)},
			{Key: "isWritablePrimary", Value: true}, {Key: "secondary", Value: true},
		})
		if _, err := parseHelloResponse(document); err == nil {
			t.Fatal("parseHelloResponse() accepted contradictory primary and secondary flags")
		}
	})
}

func TestParseMongoResponsesRejectsDuplicateSecurityRelevantFields(t *testing.T) {
	t.Run("duplicate hello status", func(t *testing.T) {
		document := mustMongoDocument(t, bson.D{
			{Key: "ok", Value: float64(1)}, {Key: "ok", Value: float64(0)},
			{Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)},
		})
		if _, err := parseHelloResponse(document); err == nil {
			t.Fatal("parseHelloResponse() accepted duplicate ok fields")
		}
	})
	t.Run("duplicate database name", func(t *testing.T) {
		document := mustMongoDocument(t, bson.D{
			{Key: "ok", Value: float64(1)},
			{Key: "databases", Value: bson.A{bson.D{
				{Key: "name", Value: "first"}, {Key: "name", Value: "second"},
			}}},
		})
		if _, err := parseListDatabasesResponse(document); err == nil {
			t.Fatal("parseListDatabasesResponse() accepted duplicate name fields")
		}
	})
}

func TestClassifyProbeDistinguishesParentDeadlineFromCancellation(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := ctx.Err(); err == nil {
		t.Fatal("test context should already be past its deadline")
	}
	status, _ := classifyProbeError(ctx, ctx, ctx.Err(), "MongoDB request")
	if status != report.ExecutionFailedTimeout {
		t.Fatalf("expired parent context status = %q, want failed_timeout", status)
	}
}

func parseClientMessage(t *testing.T, message []byte) (int32, bson.Raw) {
	t.Helper()
	if len(message) < 21 || int(binary.LittleEndian.Uint32(message[:4])) != len(message) {
		t.Fatalf("client OP_MSG frame has invalid length: %d bytes", len(message))
	}
	if opcode := int32(binary.LittleEndian.Uint32(message[12:16])); opcode != opMsgOpcode {
		t.Fatalf("client opcode = %d, want OP_MSG", opcode)
	}
	if flags := binary.LittleEndian.Uint32(message[16:20]); flags != 0 {
		t.Fatalf("client OP_MSG flags = %#x, want 0", flags)
	}
	if sectionKind := message[20]; sectionKind != 0 {
		t.Fatalf("client OP_MSG section kind = %d, want body section 0", sectionKind)
	}
	document := bson.Raw(message[21:])
	if err := document.Validate(); err != nil {
		t.Fatalf("client command BSON is invalid: %v", err)
	}
	return int32(binary.LittleEndian.Uint32(message[4:8])), document
}

func responseFrame(requestID, responseTo, opcode int32, document []byte) []byte {
	frame := make([]byte, 21+len(document))
	binary.LittleEndian.PutUint32(frame[:4], uint32(len(frame)))
	binary.LittleEndian.PutUint32(frame[4:8], uint32(requestID))
	binary.LittleEndian.PutUint32(frame[8:12], uint32(responseTo))
	binary.LittleEndian.PutUint32(frame[12:16], uint32(opcode))
	frame[20] = 0
	copy(frame[21:], document)
	return frame
}

func mustMongoDocument(t *testing.T, document bson.D) bson.Raw {
	t.Helper()
	encoded, err := bson.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return bson.Raw(encoded)
}
