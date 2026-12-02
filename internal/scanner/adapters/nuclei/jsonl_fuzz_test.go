package nuclei

import "testing"

func FuzzParseNucleiJSONLIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte(`{"template-id":"fixture-template","info":{"name":"Synthetic finding","severity":"info"}}`))
	f.Add([]byte("{malformed}\n{}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		_, _ = ParseJSONL(data)
	})
}
