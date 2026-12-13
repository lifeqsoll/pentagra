package fsutil

import (
	"errors"
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

type countingFS struct {
	fs.FS
	readBytes atomic.Int64
}

func (source *countingFS) Open(name string) (fs.File, error) {
	file, err := source.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingFile{File: file, source: source}, nil
}

type countingFile struct {
	fs.File
	source *countingFS
}

func (file *countingFile) Read(buffer []byte) (int, error) {
	read, err := file.File.Read(buffer)
	file.source.readBytes.Add(int64(read))
	return read, err
}

func TestReadFileBoundedRejectsBeforeReadingPastLimit(t *testing.T) {
	const limit = 1024
	source := &countingFS{FS: fstest.MapFS{
		"catalog.yaml": {Data: []byte("valid: true\n#" + strings.Repeat("x", limit+64))},
	}}
	if _, err := ReadFileBounded(source, "catalog.yaml", limit); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("ReadFileBounded() error = %v, want ErrFileTooLarge", err)
	}
	if read := source.readBytes.Load(); read > limit+1 {
		t.Fatalf("ReadFileBounded() read %d bytes; want at most %d", read, limit+1)
	}
}

func TestReadFileBoundedReadsWithinLimit(t *testing.T) {
	const want = "valid: true\n"
	source := fstest.MapFS{"catalog.yaml": {Data: []byte(want)}}
	got, err := ReadFileBounded(source, "catalog.yaml", int64(len(want)))
	if err != nil {
		t.Fatalf("ReadFileBounded() error = %v", err)
	}
	if string(got) != want {
		t.Fatalf("ReadFileBounded() = %q, want %q", got, want)
	}
}
