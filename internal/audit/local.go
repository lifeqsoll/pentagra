package audit

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"penta/internal/security"
)

const (
	maxOSReleaseBytes = 16 << 10
	maxProcTableBytes = 1 << 20
	maxLocalRecords   = 512
)

var allowedOSReleaseKeys = map[string]struct{}{
	"ID": {}, "VERSION_ID": {}, "PRETTY_NAME": {}, "NAME": {},
}

type InterfaceInfo struct {
	Name      string
	Addresses []string
}

type LinuxCollector struct {
	FS         fs.FS
	Interfaces func() ([]InterfaceInfo, error)
	Commands   LocalCommandRunner
	Home       string
	GOOS       string
	GOARCH     string
}

// Collect reads only the fixed local metadata allowlist and never opens a
// network connection. It preserves the full Linux VPS inventory for existing
// callers; profile-aware callers should use CollectProfile.
func (c LinuxCollector) Collect(ctx context.Context) (LocalSnapshot, error) {
	return c.CollectProfile(ctx, "linux-vps")
}

// CollectModule reads only the fixed local sources owned by one local module.
// The caller still records a module execution when a source is unavailable.
func (c LinuxCollector) CollectModule(ctx context.Context, moduleID string) (LocalSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return LocalSnapshot{}, err
	}
	goos := c.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "linux" {
		return LocalSnapshot{}, fmt.Errorf("local Linux inventory is supported only on Linux")
	}
	if c.FS == nil {
		c.FS = osRootFS{}
	}
	if c.Commands == nil {
		c.Commands = unavailableLocalCommandRunner{}
	}
	goarch := c.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	snapshot := newLocalSnapshot()
	switch moduleID {
	case "linux-inventory":
		snapshot.Architecture = security.Redact(goarch)
		if err := collectLocalOSMetadata(ctx, c.FS, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
		if err := collectLinuxModuleSources(ctx, c.FS, c.Commands, c.Home, &snapshot, localExtendedOptions{
			processes: true, systemd: true, firewalls: true, kubernetes: true,
			configs: localConfigPathsList(c.FS), postgres: true,
		}); err != nil {
			return LocalSnapshot{}, err
		}
	case "container-inventory":
		if err := collectLinuxModuleSources(ctx, c.FS, c.Commands, c.Home, &snapshot, localExtendedOptions{containers: true}); err != nil {
			return LocalSnapshot{}, err
		}
	case "kubernetes-inventory":
		if err := collectKubernetesManifests(ctx, c.FS, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
	case "network-inventory":
		if err := c.collectLocalInterfaces(ctx, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
		if err := c.collectLocalListeners(ctx, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
	case "proxy-inventory":
		if err := collectLinuxModuleSources(ctx, c.FS, c.Commands, c.Home, &snapshot, localExtendedOptions{
			processes: true, systemd: true, configs: []string{
				"etc/nginx/nginx.conf", "etc/haproxy/haproxy.cfg", "etc/xray/config.json",
				"etc/sing-box/config.json", "etc/hysteria/config.yaml",
			},
		}); err != nil {
			return LocalSnapshot{}, err
		}
	case "vpn-inventory":
		if err := collectLinuxModuleSources(ctx, c.FS, c.Commands, c.Home, &snapshot, localExtendedOptions{
			processes: true, systemd: true, configs: []string{
				"etc/wireguard/wg0.conf", "etc/hysteria/config.yaml", "etc/openvpn/server.conf",
				"etc/strongswan.conf", "etc/ipsec.conf", "etc/ipsec.secrets",
			},
		}); err != nil {
			return LocalSnapshot{}, err
		}
	case "core-inventory":
		if err := c.collectLocalListeners(ctx, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
	default:
		return LocalSnapshot{}, fmt.Errorf("unsupported local inventory module %q", moduleID)
	}
	snapshot.Limitations = uniqueLocalStrings(snapshot.Limitations)
	sort.Slice(snapshot.Sources, func(i, j int) bool { return snapshot.Sources[i].Source < snapshot.Sources[j].Source })
	return snapshot, nil
}

type unavailableLocalCommandRunner struct{}

func (unavailableLocalCommandRunner) Run(ctx context.Context, _ string, _ []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fs.ErrNotExist
}

// CollectProfile limits local reads to the profile's declared inventory.
// linux-vps and proxy-vpn intentionally request the full local metadata audit.
func (c LinuxCollector) CollectProfile(ctx context.Context, profile string) (LocalSnapshot, error) {
	fullInventory := profile == "linux-vps" || profile == "proxy-vpn"
	networkInventory := profile == "internal-network"
	listenerInventory := profile == "vpn" || profile == "proxy-infrastructure"
	if !fullInventory && !networkInventory && !listenerInventory {
		return LocalSnapshot{}, fmt.Errorf("unsupported local inventory profile %q", profile)
	}
	goos := c.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "linux" {
		return LocalSnapshot{}, fmt.Errorf("local Linux inventory is supported only on Linux")
	}
	if c.FS == nil {
		c.FS = osRootFS{}
	}
	goarch := c.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	snapshot := newLocalSnapshot()
	snapshot.Architecture = security.Redact(goarch)
	if fullInventory {
		if err := collectLocalOSMetadata(ctx, c.FS, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
	}
	if fullInventory || networkInventory {
		if err := c.collectLocalInterfaces(ctx, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
	}
	if fullInventory || networkInventory || listenerInventory {
		if err := c.collectLocalListeners(ctx, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
	}
	if fullInventory {
		if err := collectLinuxExtended(ctx, c.FS, c.Commands, c.Home, &snapshot); err != nil {
			return LocalSnapshot{}, err
		}
	}
	snapshot.Limitations = uniqueLocalStrings(snapshot.Limitations)
	sort.Slice(snapshot.Sources, func(i, j int) bool { return snapshot.Sources[i].Source < snapshot.Sources[j].Source })
	return snapshot, nil
}

func newLocalSnapshot() LocalSnapshot {
	return LocalSnapshot{
		OS:         nil,
		Interfaces: []LocalInterface{}, Listeners: []LocalListener{}, Processes: []LocalProcess{},
		Services: []LocalService{}, Firewalls: []FirewallState{}, Containers: []LocalContainer{},
		Configs: []LocalConfig{}, Postgres: []LocalPostgresCheck{}, Sources: []LocalSourceStatus{}, Limitations: []string{},
	}
}

func collectLocalOSMetadata(ctx context.Context, source fs.FS, snapshot *LocalSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if data, err := readBounded(source, "etc/os-release", maxOSReleaseBytes); err != nil {
		localSourceStatus(snapshot, "os-release", "skipped", "OS release metadata was unavailable or exceeded its size limit.")
	} else {
		snapshot.OS = parseOSRelease(data)
		localSourceStatus(snapshot, "os-release", "completed", "")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if data, err := readBounded(source, "proc/sys/kernel/osrelease", 4096); err != nil {
		localSourceStatus(snapshot, "kernel", "skipped", "Kernel release metadata was unavailable.")
	} else {
		snapshot.Kernel = boundedLocalValue(strings.TrimSpace(string(data)), 256)
		localSourceStatus(snapshot, "kernel", "completed", "")
	}
	return nil
}

func (c LinuxCollector) collectLocalInterfaces(ctx context.Context, snapshot *LocalSnapshot) error {
	if err := ctx.Err(); err != nil {
		localSourceStatus(snapshot, "interfaces", "failed", "interface collection was cancelled.")
		return err
	}
	interfaces := c.Interfaces
	if interfaces == nil {
		interfaces = systemInterfaces
	}
	items, err := interfaces()
	if err != nil {
		localSourceStatus(snapshot, "interfaces", "skipped", "Network interface addresses were unavailable.")
	} else {
		snapshot.Interfaces = normalizeInterfaces(items)
		localSourceStatus(snapshot, "interfaces", "completed", "")
	}
	return nil
}

func (c LinuxCollector) collectLocalListeners(ctx context.Context, snapshot *LocalSnapshot) error {
	listenerPartial := false
	for _, table := range []struct {
		path     string
		protocol string
		tcp      bool
	}{
		{"proc/net/tcp", "tcp", true}, {"proc/net/tcp6", "tcp", true},
		{"proc/net/udp", "udp", false}, {"proc/net/udp6", "udp", false},
	} {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, readErr := readBounded(c.FS, table.path, maxProcTableBytes)
		if readErr != nil {
			listenerPartial = true
			continue
		}
		snapshot.Listeners = append(snapshot.Listeners, parseProcListeners(data, table.protocol, table.tcp)...)
		if len(snapshot.Listeners) >= maxLocalRecords {
			snapshot.Listeners = snapshot.Listeners[:maxLocalRecords]
			snapshot.Limitations = append(snapshot.Limitations, "Listener inventory reached its record limit.")
			break
		}
	}
	if listenerPartial {
		localSourceStatus(snapshot, "listeners", "partial", "One or more procfs listener tables were unavailable.")
	} else {
		localSourceStatus(snapshot, "listeners", "completed", "")
	}
	snapshot.Listeners = uniqueLocalListeners(snapshot.Listeners)
	return nil
}

func parseOSRelease(data []byte) map[string]string {
	result := make(map[string]string)
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 1024), maxOSReleaseBytes)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), "=")
		if !found {
			continue
		}
		if _, allowed := allowedOSReleaseKeys[key]; !allowed {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			if decoded, err := strconv.Unquote(value); err == nil {
				value = decoded
			}
		} else if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
			value = value[1 : len(value)-1]
		}
		if value = boundedLocalValue(value, 256); value != "" {
			result[key] = value
		}
	}
	return result
}

func parseProcListeners(data []byte, protocol string, tcp bool) []LocalListener {
	lines := strings.Split(string(data), "\n")
	listeners := make([]LocalListener, 0)
	for i, line := range lines {
		if i == 0 || i > maxLocalRecords {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if tcp && fields[3] != "0A" {
			continue
		}
		localAddress := fields[1]
		colon := strings.LastIndexByte(localAddress, ':')
		if colon < 0 || colon+1 >= len(localAddress) {
			continue
		}
		portBytes, err := hex.DecodeString(localAddress[colon+1:])
		if err != nil || len(portBytes) != 2 {
			continue
		}
		port := int(portBytes[0])<<8 | int(portBytes[1])
		if port < 1 || port > 65535 {
			continue
		}
		listeners = append(listeners, LocalListener{Protocol: protocol, Port: port})
	}
	return listeners
}

func normalizeInterfaces(items []InterfaceInfo) []LocalInterface {
	result := make([]LocalInterface, 0, min(len(items), 64))
	for _, item := range items {
		if len(result) >= 64 {
			break
		}
		name := boundedLocalValue(item.Name, 64)
		if name == "" {
			continue
		}
		addresses := make([]string, 0, min(len(item.Addresses), 32))
		for _, raw := range item.Addresses {
			if len(addresses) >= 32 {
				break
			}
			prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
			if err != nil {
				if address, addrErr := netip.ParseAddr(strings.TrimSpace(raw)); addrErr == nil {
					addresses = append(addresses, address.Unmap().String())
				}
				continue
			}
			addresses = append(addresses, prefix.String())
		}
		sort.Strings(addresses)
		result = append(result, LocalInterface{Name: name, Addresses: uniqueLocalStrings(addresses)})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func uniqueLocalListeners(input []LocalListener) []LocalListener {
	sort.Slice(input, func(i, j int) bool {
		if input[i].Protocol == input[j].Protocol {
			return input[i].Port < input[j].Port
		}
		return input[i].Protocol < input[j].Protocol
	})
	result := input[:0]
	for _, item := range input {
		if len(result) == 0 || result[len(result)-1] != item {
			result = append(result, item)
		}
	}
	return result
}

func uniqueLocalStrings(input []string) []string {
	sort.Strings(input)
	result := input[:0]
	for _, value := range input {
		if value == "" || len(result) > 0 && result[len(result)-1] == value {
			continue
		}
		result = append(result, value)
	}
	return result
}

func boundedLocalValue(value string, limit int) string {
	value = security.Redact(strings.TrimSpace(value))
	if len(value) > limit {
		value = value[:limit]
	}
	return value
}

func readBounded(source fs.FS, name string, limit int64) ([]byte, error) {
	file, err := source.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("source exceeds bounded read limit")
	}
	return data, nil
}

type osRootFS struct{}

func (osRootFS) Open(name string) (fs.File, error) {
	return os.Open("/" + strings.TrimPrefix(name, "/"))
}

func systemInterfaces() ([]InterfaceInfo, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	result := make([]InterfaceInfo, 0, len(interfaces))
	for _, iface := range interfaces {
		addresses, addressErr := iface.Addrs()
		if addressErr != nil {
			continue
		}
		item := InterfaceInfo{Name: iface.Name, Addresses: make([]string, 0, len(addresses))}
		for _, address := range addresses {
			item.Addresses = append(item.Addresses, address.String())
		}
		result = append(result, item)
	}
	return result, nil
}

func localIndicatorPorts(profileID string, listeners []LocalListener) []int {
	var candidates map[int]struct{}
	switch profileID {
	case "vpn":
		candidates = map[int]struct{}{500: {}, 4500: {}, 1194: {}, 51820: {}}
	case "proxy-infrastructure":
		candidates = map[int]struct{}{1080: {}, 3128: {}, 8118: {}, 8080: {}, 8888: {}}
	default:
		return nil
	}
	seen := make(map[int]struct{})
	for _, listener := range listeners {
		if _, ok := candidates[listener.Port]; ok {
			seen[listener.Port] = struct{}{}
		}
	}
	ports := make([]int, 0, len(seen))
	for port := range seen {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	return ports
}
