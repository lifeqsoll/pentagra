package config

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzLoadStrictConfigIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte("scanner:\n  concurrency: 2\n  rate: 1\n  timeout: 5s\n"))
	f.Add([]byte("safety:\n  allow_dos: true\n"))
	f.Add([]byte("general:\n  unknown_option: true\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = Load(path)
	})
}
