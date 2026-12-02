// Package requestgate carries the scheduler's shared scan and module rate
// gates into adapters that issue follow-up requests during one task.
package requestgate

import "context"

type key struct{}

type Gate interface {
	Wait(context.Context) error
}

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
