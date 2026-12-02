//go:build linux

package nuclei

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSafeTemplateFilesRejectsSpecialAndOversizedFiles(t *testing.T) {
	root := t.TempDir()
	fifoPath := filepath.Join(root, "pipe.yaml")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := safeTemplateFiles(root); err == nil {
		t.Fatal("template walker accepted a FIFO as YAML without opening it")
	}
	if err := os.Remove(fifoPath); err != nil {
		t.Fatal(err)
	}
	largePath := filepath.Join(root, "large.yaml")
	file, err := os.Create(largePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate((128 << 10) + 1); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := safeTemplateFiles(root); err == nil {
		t.Fatal("template walker accepted a file larger than the parser limit")
	}
}
