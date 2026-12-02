package nmap

import (
	"fmt"
	"strings"
	"testing"

	"penta/internal/scanner"
	"penta/internal/target"
)

func syntheticNmapXML(hostCount int) []byte {
	var output strings.Builder
	output.WriteString(`<nmaprun>`)
	for index := 1; index <= hostCount; index++ {
		fmt.Fprintf(&output, `<host><status state="up"/><address addr="192.0.2.%d" addrtype="ipv4"/><hostnames><hostname name="fixture-%d.invalid" type="user"/></hostnames><ports><port protocol="tcp" portid="443"><state state="open" reason="syn-ack"/><service name="https" product="fixture-service" version="1.0"/></port></ports></host>`, index, index)
	}
	output.WriteString(`</nmaprun>`)
	return []byte(output.String())
}

func BenchmarkParseSyntheticNmapXML(b *testing.B) {
	for _, hostCount := range []int{32, 128} {
		b.Run(fmt.Sprintf("hosts-%d", hostCount), func(b *testing.B) {
			input := syntheticNmapXML(hostCount)
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := ParseXML(input); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkNormalizeSyntheticNmapHosts(b *testing.B) {
	for _, hostCount := range []int{32, 128} {
		b.Run(fmt.Sprintf("hosts-%d", hostCount), func(b *testing.B) {
			hosts, err := ParseXML(syntheticNmapXML(hostCount))
			if err != nil {
				b.Fatal(err)
			}
			task := scanner.Task{Target: target.Target{Kind: target.KindNetwork, Host: "192.0.2.0/24"}}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_ = Normalize(task, hosts)
			}
		})
	}
}
