package audit

import (
	"context"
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
		{module: "linux-inventory", allowed: map[string]bool{"os-release": true, "kernel": true, "processes": true, "systemd": true, "service-configs": true, "postgres/local-permissions": true, "postgres/secret-indicators": true, "orchestration/kubernetes": true}},
		{module: "network-inventory", allowed: map[string]bool{"interfaces": true, "listeners": true}},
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
				if !test.allowed[source.Source] && !(test.module == "linux-inventory" && (strings.HasPrefix(source.Source, "firewall/") || strings.HasPrefix(source.Source, "containers/"))) {
					t.Errorf("module collected undeclared source %q (%s)", source.Source, source.Status)
				}
			}
			if test.module != "linux-inventory" && (snapshot.OS != nil || snapshot.Architecture != "" || snapshot.Kernel != "") {
				t.Errorf("module %s included undeclared OS metadata: %#v", test.module, snapshot)
			}
			if interfaceCalls != boolCount(test.module == "network-inventory") {
				t.Errorf("interface calls = %d, module %s", interfaceCalls, test.module)
			}
			if test.module != "linux-inventory" && test.module != "proxy-inventory" && test.module != "vpn-inventory" && len(commandCalls) != 0 {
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
	for _, source := range []string{"systemd", "firewall/nftables", "containers/docker"} {
		status, ok := localStatus(snapshot.Sources, source)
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
	containers, containersOK := parseContainerList([]byte("{\"ID\":\"c1\",\"Names\":\"api\",\"Image\":\"example/api:1\",\"Ports\":\"0.0.0.0:8080->80/tcp\"}\n"))
	if !containersOK || len(containers) != 1 || containers[0].Name != "api" || !strings.Contains(containers[0].Ports, "8080") {
		t.Fatalf("containers = %#v", containers)
	}
	mounts := parseContainerMounts([]byte(`[{"Type":"bind","Source":"/var/run/docker.sock","Destination":"/var/run/docker.sock","RW":true},{"Type":"volume","Source":"db-data","Destination":"/var/lib/postgresql/data","RW":true}]`))
	if len(mounts) != 2 || !mounts[0].Sensitive || !mounts[1].ReadWrite {
		t.Fatalf("container mounts = %#v", mounts)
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

type unavailableLocalCommands struct{}

func (unavailableLocalCommands) Run(_ context.Context, name string, _ []string) ([]byte, error) {
	return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
}

type recordingLocalCommands struct{ calls *[]string }

func (commands recordingLocalCommands) Run(_ context.Context, name string, _ []string) ([]byte, error) {
	*commands.calls = append(*commands.calls, name)
	return nil, fmt.Errorf("unexpected local command %q", name)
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
