package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os/exec"
	"reflect"
	"strings"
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
		"proc/net/route":            {Data: []byte("Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\neth0 00000000 0102A8C0 0003 0 0 100 00000000 0 0 0\n")},
		"proc/net/ipv6_route":       {Data: []byte("20010db8000000000000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000001 0000000a 00000000 00000000 00000001 eth0\n")},
		"etc/not-allowlisted":       {Data: []byte("secret file")},
	}
	collector := LinuxCollector{
		FS: files, GOOS: "linux", GOARCH: "amd64", Commands: unavailableLocalCommands{},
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
	if len(snapshot.Routes) != 2 {
		t.Fatalf("routes = %#v, want IPv4 and IPv6 routes", snapshot.Routes)
	}
	if snapshot.Routes[0].Family != "ipv4" || snapshot.Routes[0].Destination != "0.0.0.0/0" || snapshot.Routes[0].Gateway != "192.168.2.1" || snapshot.Routes[0].Interface != "eth0" || snapshot.Routes[0].Metric != 100 {
		t.Fatalf("IPv4 route = %#v", snapshot.Routes[0])
	}
	if snapshot.Routes[1].Family != "ipv6" || snapshot.Routes[1].Destination != "2001:db8::/64" || snapshot.Routes[1].Gateway != "::1" || snapshot.Routes[1].Interface != "eth0" || snapshot.Routes[1].Metric != 10 {
		t.Fatalf("IPv6 route = %#v", snapshot.Routes[1])
	}
}

func TestProcRouteParsersSkipDownRoutesAndReportMalformedRows(t *testing.T) {
	ipv4 := "Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n" +
		"eth0 0002A8C0 00000000 0001 0 0 10 00FFFFFF 0 0 0\n" +
		"eth1 00000000 0102A8C0 0000 0 0 20 00000000 0 0 0\n" +
		"malformed route\n"
	v4Routes, v4Partial := parseProcIPv4Routes([]byte(ipv4))
	if !v4Partial || len(v4Routes) != 1 || v4Routes[0].Destination != "192.168.2.0/24" || v4Routes[0].Gateway != "" || v4Routes[0].Metric != 10 {
		t.Fatalf("IPv4 routes = %#v, partial=%t", v4Routes, v4Partial)
	}
	ipv6 := "20010db8000000000000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000001 00000000 00000000 00000000 eth1\n" +
		"20010db8000000000000000000000000 40 20010db8000000000000000000000001 40 00000000000000000000000000000000 0000000a 00000000 00000000 00000001 eth0\n" +
		"malformed route row\n"
	v6Routes, v6Partial := parseProcIPv6Routes([]byte(ipv6))
	if !v6Partial || len(v6Routes) != 1 || v6Routes[0].Destination != "2001:db8::/64" || v6Routes[0].SourcePrefix != "2001:db8::/64" || v6Routes[0].Interface != "eth0" || v6Routes[0].Metric != 10 {
		t.Fatalf("IPv6 routes = %#v, partial=%t", v6Routes, v6Partial)
	}
}

func TestLinuxCollectorProfileSkipsSourcesOutsideNarrowInventory(t *testing.T) {
	for _, test := range []struct {
		profile            string
		wantInterfaceCalls int
	}{
		{profile: "internal-network", wantInterfaceCalls: 1},
		{profile: "vpn"},
		{profile: "proxy-infrastructure"},
	} {
		t.Run(test.profile, func(t *testing.T) {
			var interfaceCalls int
			var commandCalls []string
			collector := LinuxCollector{
				FS: fstest.MapFS{
					"etc/os-release":            {Data: []byte("ID=example\n")},
					"proc/sys/kernel/osrelease": {Data: []byte("6.1-test\n")},
					"proc/net/tcp":              {Data: []byte("sl local_address rem_address st tx_queue\n0: 00000000:1F90 00000000:0000 0A 0:0\n")},
				},
				GOOS: "linux",
				Interfaces: func() ([]InterfaceInfo, error) {
					interfaceCalls++
					return []InterfaceInfo{{Name: "eth0", Addresses: []string{"192.0.2.10/24"}}}, nil
				},
				Commands: recordingLocalCommands{calls: &commandCalls},
			}
			profiled, ok := any(collector).(interface {
				CollectProfile(context.Context, string) (LocalSnapshot, error)
			})
			if !ok {
				t.Fatal("LinuxCollector does not support profile-specific collection")
			}
			snapshot, err := profiled.CollectProfile(context.Background(), test.profile)
			if err != nil {
				t.Fatalf("CollectProfile(): %v", err)
			}
			if snapshot.OS["ID"] != "" || snapshot.Kernel != "" || len(snapshot.Processes) != 0 || len(snapshot.Services) != 0 || len(snapshot.Configs) != 0 || len(snapshot.Postgres) != 0 {
				t.Fatalf("narrow profile collected unrelated host data: %#v", snapshot)
			}
			if interfaceCalls != test.wantInterfaceCalls {
				t.Fatalf("interface calls = %d, want %d", interfaceCalls, test.wantInterfaceCalls)
			}
			if len(commandCalls) != 0 {
				t.Fatalf("narrow profile invoked optional commands: %v", commandCalls)
			}
			if len(snapshot.Listeners) != 1 || snapshot.Listeners[0].Port != 8080 {
				t.Fatalf("listener inventory = %#v, want port 8080", snapshot.Listeners)
			}
		})
	}
}

func TestLinuxCollectorModuleCollectionUsesOnlyDeclaredSources(t *testing.T) {
	for _, test := range []struct {
		module  string
		allowed map[string]bool
	}{
		{module: "linux-inventory", allowed: map[string]bool{"os-release": true, "kernel": true, "processes": true, "systemd": true, "service-configs": true, "postgres/local-permissions": true, "postgres/secret-indicators": true, "orchestration/kubernetes": true, "routes/ipv4": true, "routes/ipv6": true}},
		{module: "container-inventory", allowed: map[string]bool{"containers/docker": true, "containers/podman": true}},
		{module: "kubernetes-inventory", allowed: map[string]bool{"orchestration/kubernetes-manifests": true}},
		{module: "network-inventory", allowed: map[string]bool{"interfaces": true, "listeners": true, "routes/ipv4": true, "routes/ipv6": true}},
		{module: "proxy-inventory", allowed: map[string]bool{"processes": true, "systemd": true, "service-configs": true}},
		{module: "vpn-inventory", allowed: map[string]bool{"processes": true, "systemd": true, "service-configs": true}},
		{module: "core-inventory", allowed: map[string]bool{"listeners": true}},
	} {
		t.Run(test.module, func(t *testing.T) {
			files := trackingLocalFS{reads: make(map[string]bool), base: fstest.MapFS{
				"etc/os-release":                        {Data: []byte("ID=example\n")},
				"proc/sys/kernel/osrelease":             {Data: []byte("6.1-test\n")},
				"proc/net/tcp":                          {Data: []byte("sl local_address rem_address st tx_queue\n0: 00000000:1F90 00000000:0000 0A 0:0\n")},
				"proc/net/tcp6":                         {Data: []byte("sl local_address rem_address st tx_queue\n")},
				"proc/net/udp":                          {Data: []byte("sl local_address rem_address st tx_queue\n")},
				"proc/net/udp6":                         {Data: []byte("sl local_address rem_address st tx_queue\n")},
				"proc/net/route":                        {Data: []byte("Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n")},
				"proc/net/ipv6_route":                   {Data: []byte{}},
				"proc/101/comm":                         {Data: []byte("xray\n")},
				"proc/101/cmdline":                      {Data: []byte("/usr/bin/xray\x00run\x00--token=local-secret\x00")},
				"etc/nginx/nginx.conf":                  {Data: []byte("server_tokens on;\n# token=proxy-secret\n")},
				"etc/wireguard/wg0.conf":                {Data: []byte("PrivateKey = vpn-secret\n")},
				"etc/postgresql/postgresql.conf":        {Data: []byte("listen_addresses = '*';\n")},
				"var/lib/postgresql/16/main/PG_VERSION": {Data: []byte("16\n")},
			}}
			var commandCalls []string
			commands := recordingLocalCommands{calls: &commandCalls}
			interfaceCalls := 0
			collector := LinuxCollector{
				FS: files, GOOS: "linux", Home: "/home/test", Commands: commands,
				Interfaces: func() ([]InterfaceInfo, error) {
					interfaceCalls++
					return []InterfaceInfo{{Name: "eth0", Addresses: []string{"192.0.2.3/24"}}}, nil
				},
			}
			profiled, ok := any(collector).(interface {
				CollectModule(context.Context, string) (LocalSnapshot, error)
			})
			if !ok {
				t.Fatal("LinuxCollector does not support module-specific collection")
			}
			snapshot, err := profiled.CollectModule(context.Background(), test.module)
			if err != nil {
				t.Fatalf("CollectModule(): %v", err)
			}
			for _, source := range snapshot.Sources {
				if !test.allowed[source.Source] && !(test.module == "linux-inventory" && strings.HasPrefix(source.Source, "firewall/")) {
					t.Errorf("module collected undeclared source %q (%s)", source.Source, source.Status)
				}
			}
			if test.module != "linux-inventory" && (snapshot.OS != nil || snapshot.Architecture != "" || snapshot.Kernel != "") {
				t.Errorf("module %s included undeclared OS metadata: %#v", test.module, snapshot)
			}
			if interfaceCalls != boolCount(test.module == "network-inventory") {
				t.Errorf("interface calls = %d, module %s", interfaceCalls, test.module)
			}
			if test.module != "linux-inventory" && test.module != "proxy-inventory" && test.module != "vpn-inventory" && test.module != "container-inventory" && len(commandCalls) != 0 {
				t.Errorf("module %s invoked optional commands: %v", test.module, commandCalls)
			}
			if test.module == "network-inventory" || test.module == "core-inventory" {
				for path := range files.reads {
					if strings.HasPrefix(path, "proc/") && !strings.HasPrefix(path, "proc/net/") {
						t.Errorf("module %s read unrelated procfs path %q", test.module, path)
					}
					if path == "etc/os-release" || path == "proc/sys/kernel/osrelease" {
						t.Errorf("module %s read OS metadata path %q", test.module, path)
					}
				}
			}
			if test.module == "proxy-inventory" || test.module == "vpn-inventory" {
				for path := range files.reads {
					if path == "etc/os-release" || path == "proc/sys/kernel/osrelease" || strings.HasPrefix(path, "proc/net/") || strings.Contains(path, "postgresql") {
						t.Errorf("module %s opened unrelated local source %q", test.module, path)
					}
				}
				for _, process := range snapshot.Processes {
					joined := strings.Join(process.Arguments, " ")
					if strings.Contains(joined, "local-secret") || !strings.Contains(joined, "[REDACTED]") {
						t.Errorf("process arguments not safely redacted: %#v", process)
					}
				}
				for _, config := range snapshot.Configs {
					if strings.Contains(config.Path, "nginx") && test.module == "vpn-inventory" || strings.Contains(config.Path, "wireguard") && test.module == "proxy-inventory" {
						t.Errorf("module %s collected unrelated config %q", test.module, config.Path)
					}
				}
			}
		})
	}
}

func TestLinuxCollectorModuleCollectionRejectsUnsupportedPlatform(t *testing.T) {
	collector := LinuxCollector{FS: fstest.MapFS{}, GOOS: "darwin"}
	profiled, ok := any(collector).(interface {
		CollectModule(context.Context, string) (LocalSnapshot, error)
	})
	if !ok {
		t.Fatal("LinuxCollector does not support module-specific collection")
	}
	if _, err := profiled.CollectModule(context.Background(), "linux-inventory"); err == nil || !strings.Contains(err.Error(), "only on Linux") {
		t.Fatalf("CollectModule() error = %v, want unsupported platform error", err)
	}
}

func TestModuleCollectionSkipsUnmanagedOptionalCommands(t *testing.T) {
	collector := LinuxCollector{FS: fstest.MapFS{"etc/os-release": {Data: []byte("ID=example\n")}}, GOOS: "linux"}
	snapshot, err := collector.CollectModule(context.Background(), "linux-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	for _, source := range []string{"systemd", "firewall/nftables"} {
		status, ok := localStatus(snapshot.Sources, source)
		if !ok || status.Status != "skipped" || status.Reason == "" {
			t.Errorf("unmanaged source %q status = %#v, found=%v; want explicit skip", source, status, ok)
		}
	}
	containerSnapshot, err := collector.CollectModule(context.Background(), "container-inventory")
	if err != nil {
		t.Fatalf("container-inventory CollectModule(): %v", err)
	}
	for _, source := range []string{"containers/docker", "containers/podman"} {
		status, ok := localStatus(containerSnapshot.Sources, source)
		if !ok || status.Status != "skipped" || status.Reason == "" {
			t.Errorf("unmanaged source %q status = %#v, found=%v; want explicit skip", source, status, ok)
		}
	}
}

func boolCount(value bool) int {
	if value {
		return 1
	}
	return 0
}

type trackingLocalFS struct {
	base  fs.FS
	reads map[string]bool
}

func (source trackingLocalFS) Open(name string) (fs.File, error) {
	if source.reads == nil {
		source.reads = make(map[string]bool)
	}
	source.reads[name] = true
	return source.base.Open(name)
}

func (source trackingLocalFS) Stat(name string) (fs.FileInfo, error) {
	return fs.Stat(source.base, name)
}

func TestLinuxCollectorSkipsMissingSourcesAndRejectsNonLinux(t *testing.T) {
	collector := LinuxCollector{FS: fstest.MapFS{}, GOOS: "linux", Commands: unavailableLocalCommands{}, Interfaces: func() ([]InterfaceInfo, error) { return nil, nil }}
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

func TestLinuxCollectorCollectsAndRedactsProcesses(t *testing.T) {
	files := fstest.MapFS{
		"etc/os-release":   {Data: []byte("NAME=Example\n")},
		"proc/123/comm":    {Data: []byte("xray\n")},
		"proc/123/cmdline": {Data: []byte("/usr/bin/xray\x00run\x00--token=top-secret\x00-p\x00hidden-pass\x00")},
	}
	collector := LinuxCollector{FS: files, GOOS: "linux", Commands: unavailableLocalCommands{}}
	snapshot, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect(): %v", err)
	}
	if len(snapshot.Processes) != 1 {
		t.Fatalf("process inventory = %#v", snapshot.Processes)
	}
	joined := strings.Join(snapshot.Processes[0].Arguments, " ")
	if !strings.Contains(joined, "[REDACTED]") || strings.Contains(joined, "top-secret") || strings.Contains(joined, "hidden-pass") {
		t.Fatalf("process arguments were not redacted: %#v", snapshot.Processes[0])
	}
	if snapshot.Processes[0].Name != "xray" || snapshot.Processes[0].Binary != "/usr/bin/xray" {
		t.Fatalf("process identity = %#v", snapshot.Processes[0])
	}
}

func TestProcessArgumentRedactionCoversShortPasswordAliases(t *testing.T) {
	got := redactProcessArguments([]string{"service", "--pass", "first-secret", "--pwd=second-secret"})
	want := []string{"service", "--pass", "[REDACTED]", "--pwd=[REDACTED]"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("redactProcessArguments() = %#v, want %#v", got, want)
	}
}

func TestProcessArgumentRedactionCoversAttachedMySQLAndRedisPasswords(t *testing.T) {
	got := redactProcessArguments([]string{"mysqldump", "-pMySQL-secret", "redis-cli", "-a", "Redis-secret"})
	joined := strings.Join(got, " ")
	for _, secret := range []string{"MySQL-secret", "Redis-secret"} {
		if strings.Contains(joined, secret) {
			t.Errorf("redactProcessArguments() leaked %q in %#v", secret, got)
		}
	}
}

func TestProcessArgumentRedactionCoversAttachedShortPasswordAlias(t *testing.T) {
	got := redactProcessArguments([]string{"service", "-wwrapped-secret"})
	want := []string{"service", "-w[REDACTED]"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("redactProcessArguments() = %#v, want %#v", got, want)
	}
}

func TestProcessArgumentRedactionKeepsBenignKeyboardOptionVisible(t *testing.T) {
	got := redactProcessArguments([]string{"service", "--keyboard-layout", "us", "--encryption-key", "fixture-key-material"})
	want := []string{"service", "--keyboard-layout", "us", "--encryption-key", "[REDACTED]"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("redactProcessArguments() = %#v, want %#v", got, want)
	}
}

func TestLinuxCollectorRedactsKeyMaterialFromProcessArguments(t *testing.T) {
	files := fstest.MapFS{
		"proc/123/comm":    {Data: []byte("credential-worker\n")},
		"proc/123/cmdline": {Data: []byte("/usr/bin/worker\x00--encryption-key\x00key-material-one\x00--key=key-material-two\x00-kkey-material-three\x00")},
	}
	snapshot := newLocalSnapshot()
	if err := collectLocalProcesses(context.Background(), files, &snapshot); err != nil {
		t.Fatalf("collectLocalProcesses(): %v", err)
	}
	if len(snapshot.Processes) != 1 {
		t.Fatalf("process inventory = %#v, want one synthetic process", snapshot.Processes)
	}
	want := []string{"/usr/bin/worker", "--encryption-key", "[REDACTED]", "--key=[REDACTED]", "-k[REDACTED]"}
	if !reflect.DeepEqual(snapshot.Processes[0].Arguments, want) {
		t.Fatalf("process arguments = %#v, want %#v", snapshot.Processes[0].Arguments, want)
	}
}

func TestLinuxCollectorMissingOptionalCommandsDegradePerSource(t *testing.T) {
	collector := LinuxCollector{
		FS: fstest.MapFS{"etc/os-release": {Data: []byte("NAME=Example\n")}}, GOOS: "linux",
		Commands: unavailableLocalCommands{},
	}
	snapshot, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("missing optional commands aborted collection: %v", err)
	}
	if snapshot.OS["NAME"] != "Example" {
		t.Fatalf("independent OS source was lost: %#v", snapshot.OS)
	}
	for _, source := range []string{"systemd", "firewall/nftables", "containers/docker"} {
		status, ok := localStatus(snapshot.Sources, source)
		if !ok || status.Status != "skipped" || status.Reason == "" {
			t.Errorf("source %q status = %#v, exists=%v; want explicit skip reason", source, status, ok)
		}
	}
}

func TestToolManagerCommandOutcomePreservesSkipAndFailureReasons(t *testing.T) {
	for _, test := range []struct {
		status string
		want   string
	}{
		{status: "skipped", want: "optional local utility is not installed according to Tool Manager."},
		{status: "failed", want: "optional local command exceeded its execution timeout."},
	} {
		err := localOutcomeError{status: test.status, reason: test.want}
		if got := localCommandStatus(err); got != test.status {
			t.Errorf("localCommandStatus() = %q, want %q", got, test.status)
		}
		if got := localCommandReason(err); got != test.want {
			t.Errorf("localCommandReason() = %q, want %q", got, test.want)
		}
	}
}

type localOutcomeError struct{ status, reason string }

func (err localOutcomeError) Error() string { return err.reason }
func (err localOutcomeError) LocalCommandOutcome() (string, string) {
	return err.status, err.reason
}

func TestLinuxCollectorRecordsUnreadableAllowlistedConfigWithoutAborting(t *testing.T) {
	files := deniedLocalFS{
		base:   fstest.MapFS{"etc/os-release": {Data: []byte("NAME=Example\n")}, "etc/nginx/nginx.conf": {Data: []byte("server_tokens off;\n")}},
		denied: "etc/nginx/nginx.conf",
	}
	collector := LinuxCollector{FS: files, GOOS: "linux", Commands: unavailableLocalCommands{}}
	snapshot, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("unreadable optional config aborted local inventory: %v", err)
	}
	status, ok := localStatus(snapshot.Sources, "service-configs")
	if !ok || status.Status != "partial" || status.Reason == "" {
		t.Fatalf("service config status = %#v, exists=%v; want partial with a reason", status, ok)
	}
	if snapshot.OS["NAME"] != "Example" {
		t.Fatalf("unrelated OS inventory was lost after config read error: %#v", snapshot.OS)
	}
}

func TestLocalParsersNormalizeSystemdFirewallAndContainerMetadata(t *testing.T) {
	services := parseSystemdServices([]byte("ssh.service loaded active running OpenSSH server\nfailed.service loaded failed failed Example token=secret\n"))
	if len(services) != 2 || services[1].Name != "ssh.service" || services[0].State != "failed" || strings.Contains(services[0].Description, "token=secret") {
		t.Fatalf("systemd services = %#v", services)
	}
	firewall, firewallOK := parseFirewallState("firewall/ufw", []byte("Status: active\nLogging: on (low)\nDefault: deny (incoming), allow (outgoing)\n"))
	if !firewallOK || !firewall.Active || firewall.Summary == "" {
		t.Fatalf("firewall state = %#v", firewall)
	}
	containers, containersOK := parseContainerList([]byte("{\"ID\":\"abcdef012345\",\"Names\":\"api\",\"Image\":\"example/api:1\",\"Ports\":\"0.0.0.0:8080->80/tcp\"}\n"))
	if !containersOK || len(containers) != 1 || containers[0].Name != "api" || !strings.Contains(containers[0].Ports, "8080") {
		t.Fatalf("containers = %#v", containers)
	}
	mounts := parseContainerMounts([]byte(`[{"Type":"bind","Source":"/var/run/docker.sock","Destination":"/var/run/docker.sock","RW":true},{"Type":"volume","Source":"db-data","Destination":"/var/lib/postgresql/data","RW":true}]`))
	if len(mounts) != 2 || !mounts[0].Sensitive || !mounts[0].RuntimeSocket || !mounts[1].ReadWrite {
		t.Fatalf("container mounts = %#v", mounts)
	}
	userSocket := parseContainerMounts([]byte(`[{"type":"bind","source":"/run/user/1000/podman/podman.sock","destination":"/run/user/1000/podman/podman.sock","read_write":false}]`))
	if len(userSocket) != 1 || !userSocket[0].RuntimeSocket || !userSocket[0].Sensitive {
		t.Fatalf("user Podman socket mount = %#v", userSocket)
	}
}

func TestContainerInventoryNormalizesSafeDockerAndPodmanMetadata(t *testing.T) {
	commands := &containerCommandFixture{
		lists: map[string][]byte{
			"docker": []byte("{\"ID\":\"abcdef012345\",\"Names\":\"api\",\"Image\":\"example/api:1\",\"State\":\"running\",\"Ports\":\"0.0.0.0:8443->443/tcp\"}\n"),
			"podman": []byte("[{\"Id\":\"fedcba543210\",\"Names\":[\"worker\"],\"Image\":\"example/worker:1\",\"Status\":\"Up\",\"Ports\":\"\"}]"),
		},
		inspects: map[string][]byte{
			"abcdef012345": []byte(`[{"Id":"abcdef012345","Config":{"User":"0:0","Env":["API_TOKEN=inspect-secret"]},"HostConfig":{"Privileged":true,"PidMode":"host","NetworkMode":"host","ReadonlyRootfs":false,"CapAdd":["SYS_ADMIN","NET_BIND_SERVICE"],"SecurityOpt":["seccomp=unconfined"]},"Mounts":[{"Type":"bind","Source":"/run/docker.sock","Destination":"/var/run/docker.sock","RW":true}]}]`),
			"fedcba543210": []byte(`[{"Id":"fedcba543210","Config":{"User":"worker"},"HostConfig":{"Privileged":false,"PidMode":"private","NetworkMode":"bridge","ReadonlyRootfs":true,"CapAdd":[],"SecurityOpt":[]},"Mounts":[{"Type":"volume","Source":"private-volume-name","Destination":"/data","RW":false}]}]`),
		},
	}
	collector := LinuxCollector{FS: fstest.MapFS{}, GOOS: "linux", Commands: commands}
	snapshot, err := collector.CollectModule(context.Background(), "container-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	if len(snapshot.Containers) != 2 {
		t.Fatalf("containers = %#v, want Docker and Podman records", snapshot.Containers)
	}
	if !hasContainerArgument(commands.calls, "podman", "--no-trunc") {
		t.Errorf("Podman list invocation did not request complete container IDs: %v", commands.calls)
	}
	for _, runtimeName := range []string{"docker", "podman"} {
		status, ok := localStatus(snapshot.Sources, "containers/"+runtimeName)
		if !ok || status.Status != "completed" {
			t.Errorf("%s source = %#v (exists=%v), want completed", runtimeName, status, ok)
		}
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"inspect-secret", "/run/docker.sock", "private-volume-name", "/home/alice"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Errorf("container evidence retained %q: %s", forbidden, encoded)
		}
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	containers, ok := value["containers"].([]any)
	if !ok || len(containers) != 2 {
		t.Fatalf("normalized container JSON = %s", encoded)
	}
	first := containers[0].(map[string]any)
	for field, want := range map[string]bool{
		"privileged": true, "host_pid": true, "host_network": true,
		"runs_as_root": true, "writable_rootfs": true,
		"unconfined_security_profile": true, "published_on_all_interfaces": true,
	} {
		if got, exists := first[field].(bool); !exists || got != want {
			t.Errorf("Docker field %s = %v, want %v", field, first[field], want)
		}
	}
	if !strings.Contains(string(encoded), "SYS_ADMIN") || !strings.Contains(string(encoded), "runtime_socket") || !strings.Contains(string(encoded), "sensitive_path") {
		t.Errorf("safe Docker risk indicators were not preserved: %s", encoded)
	}
}

func hasContainerArgument(calls []string, runtimeName, expected string) bool {
	for _, call := range calls {
		if strings.HasPrefix(call, runtimeName+" ") && strings.Contains(call, expected) {
			return true
		}
	}
	return false
}

func TestContainerInventoryKeepsRuntimeFailuresIndependent(t *testing.T) {
	commands := &containerCommandFixture{
		lists:    map[string][]byte{"podman": []byte("[]")},
		inspects: map[string][]byte{},
		failures: map[string]error{"docker": &exec.Error{Name: "docker", Err: exec.ErrNotFound}},
	}
	snapshot, err := (LinuxCollector{FS: fstest.MapFS{}, GOOS: "linux", Commands: commands}).CollectModule(context.Background(), "container-inventory")
	if err != nil {
		t.Fatalf("Docker absence aborted Podman collection: %v", err)
	}
	docker, dockerOK := localStatus(snapshot.Sources, "containers/docker")
	podman, podmanOK := localStatus(snapshot.Sources, "containers/podman")
	if !dockerOK || docker.Status != "skipped" || docker.Reason == "" {
		t.Errorf("Docker status = %#v, exists=%v; want explicit skip", docker, dockerOK)
	}
	if !podmanOK || podman.Status != "completed" {
		t.Errorf("Podman status = %#v, exists=%v; want completed", podman, podmanOK)
	}
}

func TestContainerInventoryNeverPassesUntrustedContainerIDsAsArguments(t *testing.T) {
	commands := &containerCommandFixture{
		lists:    map[string][]byte{"docker": []byte("{\"ID\":\"--help\",\"Names\":\"untrusted-id\",\"Image\":\"example/api:1\"}\n")},
		inspects: map[string][]byte{},
		failures: map[string]error{"podman": &exec.Error{Name: "podman", Err: exec.ErrNotFound}},
	}
	snapshot, err := (LinuxCollector{FS: fstest.MapFS{}, GOOS: "linux", Commands: commands}).CollectModule(context.Background(), "container-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	for _, call := range commands.calls {
		if strings.Contains(call, " inspect ") {
			t.Fatalf("untrusted container ID reached an argument vector: %q", call)
		}
	}
	status, ok := localStatus(snapshot.Sources, "containers/docker")
	if !ok || status.Status != "partial" || status.Reason == "" {
		t.Fatalf("invalid container ID status = %#v (exists=%v), want explicit partial status", status, ok)
	}
}

func TestContainerInventoryBatchesAndCapsInspectRequests(t *testing.T) {
	list := strings.Builder{}
	inspects := make(map[string][]byte)
	for index := 1; index <= maxContainerInspects+1; index++ {
		id := fmt.Sprintf("%012x", index)
		fmt.Fprintf(&list, "{\"ID\":%q,\"Names\":%q,\"Image\":\"example/api:1\"}\n", id, fmt.Sprintf("container-%d", index))
		inspects[id] = []byte(fmt.Sprintf(`[{"Id":%q,"Config":{"User":"app"},"HostConfig":{"ReadonlyRootfs":true},"Mounts":[]}]`, id))
	}
	commands := &containerCommandFixture{
		lists:    map[string][]byte{"docker": []byte(list.String())},
		inspects: inspects,
		failures: map[string]error{"podman": &exec.Error{Name: "podman", Err: exec.ErrNotFound}},
	}
	snapshot, err := (LinuxCollector{FS: fstest.MapFS{}, GOOS: "linux", Commands: commands}).CollectModule(context.Background(), "container-inventory")
	if err != nil {
		t.Fatalf("CollectModule(): %v", err)
	}
	if len(snapshot.Containers) != maxContainerInspects+1 {
		t.Fatalf("container count = %d, want %d", len(snapshot.Containers), maxContainerInspects+1)
	}
	inspected := 0
	for _, container := range snapshot.Containers {
		if container.Inspected {
			inspected++
		}
	}
	if inspected != maxContainerInspects {
		t.Fatalf("inspected containers = %d, want bounded maximum %d", inspected, maxContainerInspects)
	}
	docker, ok := localStatus(snapshot.Sources, "containers/docker")
	if !ok || docker.Status != "partial" || docker.Reason == "" {
		t.Fatalf("Docker source status = %#v (exists=%v), want partial with reason", docker, ok)
	}
	inspectCalls, largestBatch := 0, 0
	for _, call := range commands.calls {
		if !strings.HasPrefix(call, "docker ") || !strings.Contains(call, " inspect ") {
			continue
		}
		fields := strings.Fields(call)
		for index, field := range fields {
			if field == "inspect" {
				inspectCalls++
				largestBatch = max(largestBatch, len(fields)-index-1)
				break
			}
		}
	}
	if inspectCalls != 4 || largestBatch > containerInspectBatch {
		t.Fatalf("Docker inspect batches = %d calls, max batch %d; want 4 calls of at most %d: %v", inspectCalls, largestBatch, containerInspectBatch, commands.calls)
	}
}

func TestNginxConfigParserHandlesDirectiveTerminatorsAndComments(t *testing.T) {
	issues := parseLocalConfigIssues("etc/nginx/nginx.conf", []byte("server_tokens on; # expose version\n"))
	found := false
	for _, issue := range issues {
		if issue.ID == "server-tokens" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Nginx server_tokens directive was not detected: %#v", issues)
	}
	issues = parseLocalConfigIssues("etc/nginx/nginx.conf", []byte("server_tokens off;\n"))
	for _, issue := range issues {
		if issue.ID == "server-tokens" {
			t.Fatalf("disabled server_tokens directive produced a finding: %#v", issues)
		}
	}
}

func TestLocalConfigAllowlistAndPostgresPermissionAndSecretIndicators(t *testing.T) {
	if !localConfigAllowlisted("etc/ssh/sshd_config") || localConfigAllowlisted("home/alice/.ssh/id_rsa") || localConfigAllowlisted("etc/../etc/shadow") {
		t.Fatal("local config allowlist accepted an unsafe path or rejected an expected config")
	}
	files := fstest.MapFS{
		"etc/postgresql/16/main/postgresql.conf": {Data: []byte("listen_addresses = '*'\nssl = off\npassword_encryption = md5\n"), Mode: 0o644},
		"etc/postgresql/16/main/pg_hba.conf":     {Data: []byte("host all all 0.0.0.0/0 trust\n"), Mode: 0o644},
		"etc/xray/config.json":                   {Data: []byte(`{"uuid":"123e4567-e89b-12d3-a456-426614174000","password":"proxy-secret","port":443}`), Mode: 0o600},
		"var/lib/postgresql/16/main":             {Mode: fs.ModeDir | 0o755},
		"var/lib/postgresql/16/main/server.key":  {Data: []byte("PRIVATE KEY MATERIAL"), Mode: 0o644},
		"home/test/.pgpass":                      {Data: []byte("db:5432:*:user:secret-value\n"), Mode: 0o600},
		"etc/unlisted/service.conf":              {Data: []byte("token=never-read")},
	}
	t.Setenv("PGPASSWORD", "environment-secret")
	t.Setenv("HOME", "/home/test")
	collector := LinuxCollector{FS: files, GOOS: "linux", Commands: unavailableLocalCommands{}}
	snapshot, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect(): %v", err)
	}
	if len(snapshot.Configs) == 0 || len(snapshot.Postgres) == 0 {
		t.Fatalf("allowlisted config/PostgreSQL checks missing: configs=%#v postgres=%#v", snapshot.Configs, snapshot.Postgres)
	}
	pgpassFound := false
	for _, check := range snapshot.Postgres {
		if check.Path == "~/.pgpass" && check.Status == "present" {
			pgpassFound = true
		}
	}
	if !pgpassFound {
		t.Fatalf("password file presence was not recorded without contents: %#v", snapshot.Postgres)
	}
	configIssues := map[string]bool{}
	for _, config := range snapshot.Configs {
		for _, issue := range config.Issues {
			configIssues[issue.ID] = true
		}
	}
	if !configIssues["tls-disabled"] || !configIssues["global-trust-1"] {
		t.Fatalf("PostgreSQL config checks did not detect expected settings: %#v", snapshot.Configs)
	}
	encoded := fmt.Sprint(snapshot.Configs, snapshot.Postgres, snapshot.Sources)
	for _, secret := range []string{"secret-value", "environment-secret", "PRIVATE KEY MATERIAL", "token=never-read", "proxy-secret", "123e4567-e89b-12d3-a456-426614174000"} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("local inventory leaked %q: %s", secret, encoded)
		}
	}
	if !strings.Contains(encoded, "0644") || !strings.Contains(encoded, "PGPASSWORD") {
		t.Fatalf("permission and environment-secret indicators were not recorded: %s", encoded)
	}
}

func TestLocalConfigRejectsSymlinkAndOversizedAllowlistedFiles(t *testing.T) {
	for _, test := range []struct {
		name  string
		files fstest.MapFS
	}{
		{name: "symlink", files: fstest.MapFS{
			"etc/nginx/nginx.conf": &fstest.MapFile{Data: []byte("server_tokens on;\n"), Mode: fs.ModeSymlink},
		}},
		{name: "oversized", files: fstest.MapFS{
			"etc/nginx/nginx.conf": &fstest.MapFile{Data: bytes.Repeat([]byte("server_tokens on;\n"), int(maxLocalConfigBytes/18)+1)},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := newLocalSnapshot()
			if err := collectAllowlistedConfigPaths(context.Background(), test.files, &snapshot, []string{"etc/nginx/nginx.conf"}); err != nil {
				t.Fatalf("collectAllowlistedConfigPaths(): %v", err)
			}
			if len(snapshot.Configs) != 0 {
				t.Fatalf("unsafe or oversized config was retained: %#v", snapshot.Configs)
			}
			status, ok := localStatus(snapshot.Sources, "service-configs")
			if !ok || status.Status != "partial" || status.Reason == "" {
				t.Fatalf("service-config status = %#v, found=%t; want explicit partial", status, ok)
			}
		})
	}
}

func TestPostgresLocalPermissionSourceReportsUnreadableKnownPath(t *testing.T) {
	source := deniedLocalFS{
		base: fstest.MapFS{
			"var/lib/postgresql/16/main":            &fstest.MapFile{Mode: fs.ModeDir | 0o700},
			"var/lib/postgresql/16/main/PG_VERSION": &fstest.MapFile{Data: []byte("16\n")},
			"var/lib/postgresql/16/main/pg_wal":     &fstest.MapFile{Mode: fs.ModeDir | 0o700},
		},
		denied: "var/lib/postgresql/16/main/pg_wal",
	}
	snapshot := newLocalSnapshot()
	collectPostgresLocal(context.Background(), source, "/home/test", &snapshot)
	status, ok := localStatus(snapshot.Sources, "postgres/local-permissions")
	if !ok || status.Status != "partial" || status.Reason == "" {
		t.Fatalf("PostgreSQL local permission status = %#v, found=%t; want partial", status, ok)
	}
}

func TestPostgresLocalDoesNotFollowPasswordFileSymlink(t *testing.T) {
	source := fstest.MapFS{
		"home/test/.pgpass": &fstest.MapFile{Data: []byte("db:5432:*:user:must-not-read"), Mode: fs.ModeSymlink},
	}
	snapshot := newLocalSnapshot()
	collectPostgresLocal(context.Background(), source, "/home/test", &snapshot)
	for _, check := range snapshot.Postgres {
		if check.Path == "~/.pgpass" {
			t.Fatalf("symlinked password file was recorded as a regular file: %#v", check)
		}
	}
	status, ok := localStatus(snapshot.Sources, "postgres/secret-indicators")
	if !ok || status.Status != "partial" {
		t.Fatalf("secret indicator status = %#v, found=%t; want partial for symlink", status, ok)
	}
}

func TestPostgresLocalDoesNotFollowDataDirectorySymlink(t *testing.T) {
	source := fstest.MapFS{
		"var/lib/postgresql/16/main": &fstest.MapFile{Data: []byte("../../../../outside"), Mode: fs.ModeSymlink},
		"outside/PG_VERSION":         &fstest.MapFile{Data: []byte("16\n")},
		"outside/server.key":         &fstest.MapFile{Data: []byte("private-key-data"), Mode: 0o644},
	}
	snapshot := newLocalSnapshot()
	collectPostgresLocal(context.Background(), source, "/home/test", &snapshot)
	for _, check := range snapshot.Postgres {
		if strings.Contains(check.Path, "var/lib/postgresql/16/main") {
			t.Fatalf("symlinked PostgreSQL data path was inspected: %#v", check)
		}
	}
	status, ok := localStatus(snapshot.Sources, "postgres/local-permissions")
	if !ok || status.Status != "partial" {
		t.Fatalf("PostgreSQL local permission status = %#v, found=%t; want partial for symlink", status, ok)
	}
}

type unavailableLocalCommands struct{}

func (unavailableLocalCommands) Run(_ context.Context, name string, _ []string) ([]byte, error) {
	return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
}

type recordingLocalCommands struct{ calls *[]string }

func (commands recordingLocalCommands) Run(_ context.Context, name string, _ []string) ([]byte, error) {
	*commands.calls = append(*commands.calls, name)
	return nil, fmt.Errorf("unexpected local command %q", name)
}

type containerCommandFixture struct {
	lists    map[string][]byte
	inspects map[string][]byte
	failures map[string]error
	calls    []string
}

func (fixture *containerCommandFixture) Run(ctx context.Context, name string, args []string) ([]byte, error) {
	fixture.calls = append(fixture.calls, name+" "+strings.Join(args, " "))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := fixture.failures[name]; err != nil {
		return nil, err
	}
	for index, arg := range args {
		if arg != "ps" && arg != "inspect" {
			continue
		}
		if arg == "ps" {
			return fixture.lists[name], nil
		}
		if index+1 >= len(args) {
			return nil, fmt.Errorf("inspect ID missing")
		}
		rows := make([]json.RawMessage, 0, len(args)-index-1)
		for _, id := range args[index+1:] {
			var records []json.RawMessage
			if json.Unmarshal(fixture.inspects[id], &records) == nil {
				rows = append(rows, records...)
			}
		}
		return json.Marshal(rows)
	}
	return nil, fmt.Errorf("unsupported fixture invocation for %s", name)
}

type deniedLocalFS struct {
	base   fstest.MapFS
	denied string
}

func (source deniedLocalFS) Open(name string) (fs.File, error) {
	if name == source.denied {
		return nil, fs.ErrPermission
	}
	return source.base.Open(name)
}

func localStatus(statuses []LocalSourceStatus, source string) (LocalSourceStatus, bool) {
	for _, status := range statuses {
		if status.Source == source {
			return status, true
		}
	}
	return LocalSourceStatus{}, false
}

func TestReadLocalAllowlistedRejectsSpecialFilesBeforeOpening(t *testing.T) {
	path := "etc/nginx/nginx.conf"
	tracking := trackingLocalFS{base: fstest.MapFS{path: {Data: []byte("worker_processes auto;\n"), Mode: fs.ModeNamedPipe}}, reads: make(map[string]bool)}
	if _, _, err := readLocalAllowlisted(tracking, path, maxLocalConfigBytes); err == nil {
		t.Fatal("local configuration reader accepted a special file")
	}
	if tracking.reads[path] {
		t.Fatal("local configuration reader opened a special file before rejecting it")
	}
}
