package audit

import (
	"context"
	"testing"
	"testing/fstest"
)

func TestLinuxCollectorReadsOnlyAllowlistedMetadata(t *testing.T) {
	files := fstest.MapFS{
		"etc/os-release":            {Data: []byte("NAME=Example Linux\nID=example\nVERSION_ID=9\nPRETTY_NAME=\"Example token=xyz-secret\"\nSECRET_TOKEN=never-read\n")},
		"proc/sys/kernel/osrelease": {Data: []byte("6.1.2-test\n")},
		"proc/net/tcp":              {Data: []byte("sl local_address rem_address st tx_queue\n0: 00000000:1F90 00000000:0000 0A 0:0\n1: 00000000:16B3 00000000:0000 01 0:0\n")},
		"proc/net/tcp6":             {Data: []byte("sl local_address rem_address st tx_queue\n0: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A 0:0\n")},
		"proc/net/udp":              {Data: []byte("sl local_address rem_address st tx_queue\n0: 00000000:0035 00000000:0000 07 0:0\n")},
		"proc/net/udp6":             {Data: []byte("sl local_address rem_address st tx_queue\n")},
		"etc/not-allowlisted":       {Data: []byte("secret file")},
	}
	collector := LinuxCollector{
		FS: files, GOOS: "linux", GOARCH: "amd64",
		Interfaces: func() ([]InterfaceInfo, error) {
			return []InterfaceInfo{{Name: "eth-test", Addresses: []string{"192.0.2.4/24", "fe80::1/64"}}}, nil
		},
	}
	snapshot, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if snapshot.OS["ID"] != "example" || snapshot.OS["VERSION_ID"] != "9" || snapshot.Kernel != "6.1.2-test" {
		t.Fatalf("OS/kernel = %#v / %q", snapshot.OS, snapshot.Kernel)
	}
	if _, ok := snapshot.OS["SECRET_TOKEN"]; ok {
		t.Fatal("collector included a non-allowlisted OS release field")
	}
	if snapshot.OS["PRETTY_NAME"] != "Example token=[REDACTED]" {
		t.Fatalf("OS release value was not redacted: %q", snapshot.OS["PRETTY_NAME"])
	}
	if len(snapshot.Interfaces) != 1 || len(snapshot.Interfaces[0].Addresses) != 2 {
		t.Fatalf("interfaces = %#v", snapshot.Interfaces)
	}
	if len(snapshot.Listeners) != 3 {
		t.Fatalf("listeners = %#v, want TCP LISTEN plus TCP6 LISTEN and UDP bound ports", snapshot.Listeners)
	}
	if snapshot.Listeners[0].Port == 0 {
		t.Fatalf("listener port was not parsed: %#v", snapshot.Listeners)
	}
}

func TestLinuxCollectorSkipsMissingSourcesAndRejectsNonLinux(t *testing.T) {
	collector := LinuxCollector{FS: fstest.MapFS{}, GOOS: "linux", Interfaces: func() ([]InterfaceInfo, error) { return nil, nil }}
	snapshot, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() on missing optional sources: %v", err)
	}
	if len(snapshot.Limitations) == 0 {
		t.Fatal("missing optional sources were not reported")
	}
	collector.GOOS = "windows"
	if _, err := collector.Collect(context.Background()); err == nil {
		t.Fatal("collector accepted a non-Linux platform")
	}
}

func TestLocalIndicatorPortsAreLowConfidenceProfileSpecificHints(t *testing.T) {
	listeners := []LocalListener{{Protocol: "tcp", Port: 1194}, {Protocol: "tcp", Port: 3128}, {Protocol: "udp", Port: 51820}}
	vpn := localIndicatorPorts("vpn", listeners)
	proxy := localIndicatorPorts("proxy-infrastructure", listeners)
	if len(vpn) != 2 || len(proxy) != 1 || proxy[0] != 3128 {
		t.Fatalf("vpn indicators = %v, proxy indicators = %v", vpn, proxy)
	}
}
