package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"penta/internal/security"
)

type Format string

const (
	FormatJSON Format = "json"
	FormatText Format = "text"
)

// New creates timestamped structured logging with redaction at both the
// message and attribute boundary.
func New(output io.Writer, format Format) *slog.Logger {
	if output == nil {
		output = io.Discard
	}
	var handler slog.Handler
	options := &slog.HandlerOptions{Level: slog.LevelInfo}
	if format == FormatText {
		handler = slog.NewTextHandler(output, options)
	} else {
		handler = slog.NewJSONHandler(output, options)
	}
	return slog.New(redactingHandler{next: handler})
}

type redactingHandler struct{ next slog.Handler }

func (h redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h redactingHandler) Handle(ctx context.Context, record slog.Record) error {
	clean := slog.NewRecord(record.Time, record.Level, security.Redact(record.Message), record.PC)
	record.Attrs(func(attr slog.Attr) bool {
		clean.AddAttrs(redactAttr(attr))
		return true
	})
	return h.next.Handle(ctx, clean)
}

func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, attr := range attrs {
		clean[i] = redactAttr(attr)
	}
	return redactingHandler{next: h.next.WithAttrs(clean)}
}

func (h redactingHandler) WithGroup(name string) slog.Handler {
	return redactingHandler{next: h.next.WithGroup(security.Redact(name))}
}

func redactAttr(attr slog.Attr) slog.Attr {
	attr.Value = attr.Value.Resolve()
	if sensitiveKey(attr.Key) {
		attr.Value = slog.StringValue("[REDACTED]")
		return attr
	}
	switch attr.Value.Kind() {
	case slog.KindString:
		attr.Value = slog.StringValue(security.Redact(attr.Value.String()))
	case slog.KindGroup:
		children := attr.Value.Group()
		for i := range children {
			children[i] = redactAttr(children[i])
		}
		attr.Value = slog.GroupValue(children...)
	case slog.KindAny:
		attr.Value = slog.AnyValue(redactAny(attr.Value.Any()))
	}
	return attr
}

func redactAny(value any) any {
	switch typed := value.(type) {
	case string:
		return security.Redact(typed)
	case []byte:
		return security.Redact(string(typed))
	case map[string]any:
		return security.RedactMap(typed)
	case map[string]string:
		input := make(map[string]any, len(typed))
		for key, item := range typed {
			input[key] = item
		}
		return security.RedactMap(input)
	default:
		encoded, err := json.Marshal(value)
		if err == nil {
			decoder := json.NewDecoder(bytes.NewReader(encoded))
			decoder.UseNumber()
			var decoded any
			if decoder.Decode(&decoded) == nil {
				return redactJSONValue(decoded)
			}
		}
		return security.Redact(fmt.Sprint(value))
	}
}

func redactJSONValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return security.RedactMap(typed)
	case []any:
		for i := range typed {
			typed[i] = redactJSONValue(typed[i])
		}
		return typed
	case string:
		return security.Redact(typed)
	default:
		return value
	}
}

func sensitiveKey(key string) bool {
	normalized := strings.ToLower(key)
	normalized = strings.NewReplacer("_", "", "-", "", ".", "").Replace(normalized)
	for _, fragment := range []string{"password", "passwd", "passphrase", "secret", "token", "apikey", "clientid", "privatekey", "credential", "authorization", "uuid"} {
		if strings.Contains(normalized, fragment) {
			return true
		}
	}
	return false
}
