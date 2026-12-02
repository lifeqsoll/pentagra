package dns

import "testing"

func FuzzParseDNSJSONLIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte(`{"host":"example.test","a":["127.0.0.1"]}`))
	f.Add([]byte(`{"host":"sub.example.test","source":"fixture"}`))
	f.Add([]byte("{malformed}\n{}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		_, _ = ParseDNSXJSONL(data)
		_, _ = ParseSubfinderJSONL(data)
	})
}
