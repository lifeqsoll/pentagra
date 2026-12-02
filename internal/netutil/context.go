package netutil

import (
	"context"
	"net"
)

// CloseOnContextDone unblocks connection I/O when its operation context ends.
// The returned function stops the callback and is safe to defer.
func CloseOnContextDone(ctx context.Context, connection net.Conn) func() {
	if ctx == nil || connection == nil {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	return func() { stop() }
}
