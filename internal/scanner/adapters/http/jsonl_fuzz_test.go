package http

import "testing"

func FuzzParseHTTPXJSONLIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte(`{"url":"http://127.0.0.1/","status_code":200,"method":"HEAD"}`))
	f.Add([]byte("{malformed}\n{}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		_, _ = ParseJSONL(data)
	})
}
