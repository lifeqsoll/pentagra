// Package fsutil contains bounded helpers for reading files from virtual filesystems.
package fsutil

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
)

var (
	ErrFileTooLarge = errors.New("file exceeds maximum size")
	ErrInvalidLimit = errors.New("maximum file size must be a non-negative finite value")
)

// ReadFileBounded reads at most limit+1 bytes from source. It returns
// ErrFileTooLarge when the extra byte is present, so callers never need to
// allocate the remainder of an oversized file to reject it.
func ReadFileBounded(source fs.FS, name string, limit int64) ([]byte, error) {
	if limit < 0 || limit == math.MaxInt64 {
		return nil, ErrInvalidLimit
	}
	file, err := source.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", name, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(file, limit+1))
	closeErr := file.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read %q: %w", name, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close %q: %w", name, closeErr)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: %q exceeds %d bytes", ErrFileTooLarge, name, limit)
	}
	return data, nil
}
