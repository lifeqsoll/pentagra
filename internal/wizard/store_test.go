package wizard

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSavedAnswersRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "answers.json")
	store := Store{Path: path}
	want := Answers{
		"operating_system":     {Values: []string{"arch"}},
		"vpn":                  {Values: []string{"wireguard", "xray"}},
		"access":               {Skipped: true},
		"configuration_access": {Values: []string{"unknown"}},
	}
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for field, expected := range want {
		actual := got[field]
		if actual.Skipped != expected.Skipped || len(actual.Values) != len(expected.Values) {
			t.Fatalf("answer %q = %#v, want %#v", field, actual, expected)
		}
		for index := range expected.Values {
			if actual.Values[index] != expected.Values[index] {
				t.Fatalf("answer %q = %#v, want %#v", field, actual, expected)
			}
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("saved answer file mode = %o, want 600", info.Mode().Perm())
	}
}

func TestSavedAnswersRejectSymlinkAndOversizeFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	link := filepath.Join(dir, "answers.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"answers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) {
			t.Logf("symlink rejection check unavailable on this filesystem: %v", err)
		} else {
			t.Fatal(err)
		}
	} else {
		if _, err := (Store{Path: link}).Load(); err == nil {
			t.Fatal("symlinked answer file was accepted")
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(link, make([]byte, maxSavedAnswersBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Store{Path: link}).Load(); err == nil {
		t.Fatal("oversize answer file was accepted")
	}
}
