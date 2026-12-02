package tools

import "testing"

func FuzzVersionFromOutputIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add("[INF] Current Version: v1.2.3", "Current Version")
	f.Add("systemd 255", "systemd")
	f.Add("untrusted output with no version", "")
	f.Fuzz(func(t *testing.T, output, marker string) {
		if len(output) > 64<<10 || len(marker) > 64<<10 {
			t.Skip()
		}
		_, _ = versionFromOutput(output, marker)
	})
}
