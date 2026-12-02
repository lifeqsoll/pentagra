package nmap

import "testing"

func FuzzParseXMLIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte(`<nmaprun></nmaprun>`))
	f.Add([]byte(`<nmaprun><host><status state="up"/><address addr="127.0.0.1" addrtype="ipv4"/></host>`))
	f.Add([]byte(`<nmaprun><host><address addr="not-an-ip" addrtype="ipv4"/></host></nmaprun>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		_, _ = ParseXML(data)
	})
}
