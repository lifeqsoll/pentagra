package scope

import (
	"bytes"
	"testing"
)

func FuzzParseScopeIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte("engagement:\n  name: fixture\n  authorized: true\ntargets:\n  ips: [127.0.0.1]\n"))
	f.Add([]byte("---\nengagement: {name: fixture}\ntargets: {ips: [127.0.0.1]}\n---\n{}\n"))
	f.Add([]byte("engagement: [unterminated"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		_, _ = Parse(bytes.NewReader(data))
	})
}
