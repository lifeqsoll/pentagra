// Package requestgate carries the scheduler's shared scan and module rate
// gates into adapters that issue follow-up requests during one task.
package requestgate

import (
	"context"
	"errors"
)

type key struct{}
type postAttemptRecorderKey struct{}

type Gate interface {
	Wait(context.Context) error
}

// POSTMarkerAttempt identifies one consented plain-marker request before
// network I/O. The recorder must persist the ambiguous attempt before it
// returns nil; otherwise the adapter must not send the POST.
type POSTMarkerAttempt struct {
	TaskID    string
	Method    string
	URL       string
	Parameter string
	MarkerID  string
}

type POSTMarkerAttemptRecorder func(context.Context, POSTMarkerAttempt) error

func With(ctx context.Context, gate Gate) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, key{}, gate)
}

func Wait(ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, nil
	}
	gate, ok := ctx.Value(key{}).(Gate)
	if !ok || gate == nil {
		return false, nil
	}
	return true, gate.Wait(ctx)
}

func WithPOSTMarkerAttemptRecorder(ctx context.Context, recorder POSTMarkerAttemptRecorder) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, postAttemptRecorderKey{}, recorder)
}

func RecordPOSTMarkerAttempt(ctx context.Context, attempt POSTMarkerAttempt) error {
	if ctx == nil {
		return errors.New("POST marker attempt recorder is unavailable")
	}
	recorder, ok := ctx.Value(postAttemptRecorderKey{}).(POSTMarkerAttemptRecorder)
	if !ok || recorder == nil {
		return errors.New("POST marker attempt recorder is unavailable")
	}
	return recorder(ctx, attempt)
}
