package mongodb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	opMsgOpcode             int32 = 2013
	maxMongoMessageBytes          = 64 << 10
	maxMongoDatabases             = 4096
	minimumOPMSGWireVersion int32 = 6
)

type helloMetadata struct {
	Status         helloStatus `json:"hello_status"`
	MinWireVersion int32       `json:"min_wire_version,omitempty"`
	MaxWireVersion int32       `json:"max_wire_version,omitempty"`
	Role           string      `json:"role,omitempty"`
}

type helloStatus string

const (
	helloAccepted             helloStatus = "accepted"
	helloAuthenticationNeeded helloStatus = "authentication_required"
	helloAuthorizationDenied  helloStatus = "authorization_denied"
	helloRejected             helloStatus = "server_rejected"
)

type listingStatus string

const (
	listingAccepted             listingStatus = "anonymous_listing_accepted"
	listingAuthenticationNeeded listingStatus = "authentication_required"
	listingAuthorizationDenied  listingStatus = "authorization_denied"
	listingRejected             listingStatus = "server_rejected"
	listingIndeterminate        listingStatus = "indeterminate"
	listingNotAttempted         listingStatus = "not_attempted"
	listingUnsupportedProtocol  listingStatus = "unsupported_protocol"
)

type databaseList struct {
	Count  int           `json:"database_count,omitempty"`
	Status listingStatus `json:"anonymous_listing_status"`
}

func buildHelloMessage(requestID int32) ([]byte, error) {
	return buildCommandMessage(requestID, bson.D{
		{Key: "hello", Value: int32(1)},
		{Key: "$db", Value: "admin"},
	})
}

func buildListDatabasesMessage(requestID int32) ([]byte, error) {
	return buildCommandMessage(requestID, bson.D{
		{Key: "listDatabases", Value: int32(1)},
		{Key: "nameOnly", Value: true},
		{Key: "authorizedDatabases", Value: true},
		{Key: "$db", Value: "admin"},
	})
}

func buildCommandMessage(requestID int32, command bson.D) ([]byte, error) {
	if requestID < 1 {
		return nil, errors.New("invalid MongoDB request identifier")
	}
	document, err := bson.Marshal(command)
	if err != nil {
		return nil, errors.New("could not encode fixed MongoDB command")
	}
	messageLength := 16 + 4 + 1 + len(document)
	if messageLength > maxMongoMessageBytes {
		return nil, errors.New("MongoDB request exceeds the message size limit")
	}
	message := make([]byte, messageLength)
	binary.LittleEndian.PutUint32(message[:4], uint32(messageLength))
	binary.LittleEndian.PutUint32(message[4:8], uint32(requestID))
	// responseTo is zero for every request.
	binary.LittleEndian.PutUint32(message[12:16], uint32(opMsgOpcode))
	// The flags field is zero; no checksums, exhaust mode, or optional sections.
	message[20] = 0 // Single body section.
	copy(message[21:], document)
	return message, nil
}

func readOPMSGFrame(reader io.Reader, expectedResponseTo int32) (int32, bson.Raw, error) {
	if reader == nil || expectedResponseTo < 1 {
		return 0, nil, errors.New("invalid MongoDB response reader or request identifier")
	}
	var lengthBytes [4]byte
	if _, err := io.ReadFull(reader, lengthBytes[:]); err != nil {
		return 0, nil, fmt.Errorf("could not read MongoDB message length: %w", err)
	}
	messageLength := int64(int32(binary.LittleEndian.Uint32(lengthBytes[:])))
	if messageLength < 21 || messageLength > maxMongoMessageBytes {
		return 0, nil, errors.New("MongoDB message length is outside the accepted bounds")
	}
	frame := make([]byte, int(messageLength)-4)
	if _, err := io.ReadFull(reader, frame); err != nil {
		return 0, nil, fmt.Errorf("could not read complete MongoDB message: %w", err)
	}
	requestID := int32(binary.LittleEndian.Uint32(frame[:4]))
	responseTo := int32(binary.LittleEndian.Uint32(frame[4:8]))
	if requestID < 1 || responseTo != expectedResponseTo {
		return 0, nil, errors.New("MongoDB response identifier does not match the request")
	}
	if opcode := int32(binary.LittleEndian.Uint32(frame[8:12])); opcode != opMsgOpcode {
		return 0, nil, errors.New("MongoDB response used an unsupported opcode")
	}
	if flags := binary.LittleEndian.Uint32(frame[12:16]); flags != 0 {
		return 0, nil, errors.New("MongoDB response used unsupported OP_MSG flags")
	}
	if frame[16] != 0 {
		return 0, nil, errors.New("MongoDB response used an unsupported OP_MSG section")
	}
	document := bson.Raw(frame[17:])
	if err := document.Validate(); err != nil {
		return 0, nil, errors.New("MongoDB response BSON document is malformed")
	}
	return requestID, document, nil
}

func parseHelloResponse(document bson.Raw) (helloMetadata, error) {
	if err := document.Validate(); err != nil {
		return helloMetadata{}, errors.New("MongoDB hello response BSON is malformed")
	}
	if hasDuplicateBSONKeys(document) {
		return helloMetadata{}, errors.New("MongoDB hello response contains duplicate fields")
	}
	ok, present, valid := commandOK(document)
	if !present || !valid {
		return helloMetadata{}, errors.New("MongoDB hello response has an invalid status")
	}
	if !ok {
		return helloMetadata{Status: mongoHelloFailureStatus(document)}, nil
	}
	metadata := helloMetadata{Status: helloAccepted}
	for _, field := range []struct {
		name string
		out  *int32
	}{
		{name: "minWireVersion", out: &metadata.MinWireVersion},
		{name: "maxWireVersion", out: &metadata.MaxWireVersion},
	} {
		value := document.Lookup(field.name)
		if value.Type == 0 {
			continue
		}
		parsed, ok := value.Int32OK()
		if !ok || parsed < 0 {
			return helloMetadata{}, errors.New("MongoDB hello response has invalid wire-version metadata")
		}
		*field.out = parsed
	}
	primaryValue := document.Lookup("isWritablePrimary")
	primary, primaryOK := primaryValue.BooleanOK()
	secondaryValue := document.Lookup("secondary")
	secondary, secondaryOK := secondaryValue.BooleanOK()
	hasPrimary := primaryValue.Type != 0
	hasSecondary := secondaryValue.Type != 0
	if (!primaryOK && hasPrimary) || (!secondaryOK && hasSecondary) {
		return helloMetadata{}, errors.New("MongoDB hello response has invalid role metadata")
	}
	if hasPrimary && primary && hasSecondary && secondary {
		return helloMetadata{}, errors.New("MongoDB hello response has contradictory role metadata")
	}
	switch {
	case hasPrimary && primary:
		metadata.Role = "primary"
	case hasSecondary && secondary:
		metadata.Role = "secondary"
	case hasPrimary || hasSecondary:
		metadata.Role = "standalone_or_nonprimary"
	default:
		metadata.Role = "unknown"
	}
	if metadata.MaxWireVersion > 0 && metadata.MinWireVersion > metadata.MaxWireVersion {
		return helloMetadata{}, errors.New("MongoDB hello response has an inconsistent wire-version range")
	}
	return metadata, nil
}

func parseListDatabasesResponse(document bson.Raw) (databaseList, error) {
	if err := document.Validate(); err != nil {
		return databaseList{}, errors.New("MongoDB database-list response BSON is malformed")
	}
	if hasDuplicateBSONKeys(document) {
		return databaseList{}, errors.New("MongoDB database-list response contains duplicate fields")
	}
	ok, present, valid := commandOK(document)
	if !present || !valid {
		return databaseList{}, errors.New("MongoDB database-list response has an invalid status")
	}
	if !ok {
		return databaseList{Status: mongoCommandFailureStatus(document)}, nil
	}
	arrayValue := document.Lookup("databases")
	array, ok := arrayValue.ArrayOK()
	if !ok {
		return databaseList{}, errors.New("MongoDB successful database-list response has no database array")
	}
	if err := array.Validate(); err != nil {
		return databaseList{}, errors.New("MongoDB database-list array is malformed")
	}
	values, err := array.Values()
	if err != nil || len(values) > maxMongoDatabases {
		return databaseList{}, errors.New("MongoDB database-list array exceeds the accepted limit")
	}
	for _, value := range values {
		database, ok := value.DocumentOK()
		if !ok || database.Validate() != nil {
			return databaseList{}, errors.New("MongoDB database-list entry is malformed")
		}
		if hasDuplicateBSONKeys(database) {
			return databaseList{}, errors.New("MongoDB database-list entry contains duplicate fields")
		}
		name := database.Lookup("name")
		nameValue, ok := name.StringValueOK()
		if !ok || nameValue == "" {
			return databaseList{}, errors.New("MongoDB database-list entry has no valid name")
		}
	}
	return databaseList{Count: len(values), Status: listingAccepted}, nil
}

func mongoHelloFailureStatus(document bson.Raw) helloStatus {
	switch mongoCommandFailureStatus(document) {
	case listingAuthenticationNeeded:
		return helloAuthenticationNeeded
	case listingAuthorizationDenied:
		return helloAuthorizationDenied
	default:
		return helloRejected
	}
}

func mongoCommandFailureStatus(document bson.Raw) listingStatus {
	code := document.Lookup("code")
	if code.Type == bson.TypeInt32 || code.Type == bson.TypeInt64 {
		switch code.AsInt64() {
		case 13:
			return listingAuthorizationDenied
		case 18:
			return listingAuthenticationNeeded
		}
	}
	return listingRejected
}

func hasDuplicateBSONKeys(document bson.Raw) bool {
	elements, err := document.Elements()
	if err != nil {
		return true
	}
	seen := make(map[string]struct{}, len(elements))
	for _, element := range elements {
		key, err := element.KeyErr()
		if err != nil {
			return true
		}
		if _, exists := seen[key]; exists {
			return true
		}
		seen[key] = struct{}{}
	}
	return false
}

func commandOK(document bson.Raw) (bool, bool, bool) {
	value := document.Lookup("ok")
	if value.Type == bson.TypeDouble {
		return value.Double() == 1, true, true
	}
	if value.Type == bson.TypeInt32 || value.Type == bson.TypeInt64 {
		return value.AsInt64() == 1, true, true
	}
	return false, value.Type != 0, false
}
