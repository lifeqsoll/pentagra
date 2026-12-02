//go:build !linux

package storage

import (
	"context"
	"path/filepath"
	"sync"
)

type migrationGate struct{ token chan struct{} }

var migrationGates sync.Map

func acquireMigrationLock(ctx context.Context, lockPath string) (func() error, error) {
	key, err := filepath.Abs(lockPath)
	if err != nil {
		return nil, err
	}
	value, _ := migrationGates.LoadOrStore(key, &migrationGate{token: make(chan struct{}, 1)})
	gate := value.(*migrationGate)
	select {
	case gate.token <- struct{}{}:
		return func() error { <-gate.token; return nil }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
