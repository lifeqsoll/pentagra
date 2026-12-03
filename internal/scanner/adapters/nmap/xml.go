package nmap

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"penta/internal/security"
	"penta/internal/target"
)

const maxNmapTextRunes = 512
const maxNmapScriptOutputRunes = 2048

type ScriptResult struct {
	ID     string
	Output string
}

type Host struct {
	Address   string
	State     string
	Hostnames []string
	Ports     []Port
	Scripts   []ScriptResult
}

type ServiceClaim struct {
	Service            string
	Tunnel             string
	Product            string
	Version            string
	ExtraInfo          string
	UpstreamConfidence string
}

type Port struct {
	Port               int
	Protocol           string
	State              string
	Reason             string
	Service            string
	Tunnel             string
	Product            string
	Version            string
	ExtraInfo          string
	UpstreamConfidence string
	Scripts            []ScriptResult
	ServiceClaims      []ServiceClaim
}

type wireHost struct {
	Status struct {
		State string `xml:"state,attr"`
	} `xml:"status"`
	Addresses []struct {
		Address string `xml:"addr,attr"`
		Type    string `xml:"addrtype,attr"`
	} `xml:"address"`
	Hostnames []struct {
		Name string `xml:"name,attr"`
		Type string `xml:"type,attr"`
	} `xml:"hostnames>hostname"`
	Ports struct {
		Ports []struct {
			Protocol string `xml:"protocol,attr"`
			Port     string `xml:"portid,attr"`
			State    struct {
				State  string `xml:"state,attr"`
				Reason string `xml:"reason,attr"`
			} `xml:"state"`
			Service struct {
				Name       string `xml:"name,attr"`
				Tunnel     string `xml:"tunnel,attr"`
				Product    string `xml:"product,attr"`
				Version    string `xml:"version,attr"`
				ExtraInfo  string `xml:"extrainfo,attr"`
				Confidence string `xml:"conf,attr"`
			} `xml:"service"`
			Scripts []wireScript `xml:"script"`
		} `xml:"port"`
	} `xml:"ports"`
	HostScripts []wireScript `xml:"hostscript>script"`
}

type wireScript struct {
	ID     string `xml:"id,attr"`
	Output string `xml:"output,attr"`
}

// ParseXML streams Nmap's machine-readable XML, retaining valid hosts decoded
// before a malformed or truncated trailing record so the caller can report
// partial collection with an explicit parse status.
func ParseXML(data []byte) ([]Host, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("Nmap XML output is empty")
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = true
	var hosts []Host
	rootSeen := false
	rootClosed := false
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			if !rootSeen {
				return hosts, fmt.Errorf("Nmap XML root element is missing")
			}
			if !rootClosed {
				return hosts, fmt.Errorf("Nmap XML document is incomplete")
			}
			return mergeAndSortHosts(hosts), nil
		}
		if err != nil {
			return mergeAndSortHosts(hosts), fmt.Errorf("parse Nmap XML: %w", err)
		}
		switch element := token.(type) {
		case xml.StartElement:
			if !rootSeen {
				rootSeen = true
				if element.Name.Local != "nmaprun" {
					return nil, fmt.Errorf("Nmap XML root element is not nmaprun")
				}
			}
			if element.Name.Local == "host" {
				var raw wireHost
				if err := decoder.DecodeElement(&raw, &element); err != nil {
					return mergeAndSortHosts(hosts), fmt.Errorf("parse Nmap host record: %w", err)
				}
				host, keep, err := normalizeHost(raw)
				if err != nil {
					return mergeAndSortHosts(hosts), err
				}
				if keep {
					hosts = append(hosts, host)
				}
			}
		case xml.EndElement:
			if element.Name.Local == "nmaprun" {
				rootClosed = true
			}
		}
	}
}

func normalizeHost(raw wireHost) (Host, bool, error) {
	var address netip.Addr
	for _, item := range raw.Addresses {
		parsed, err := netip.ParseAddr(strings.TrimSpace(item.Address))
		if err != nil {
			if item.Type == "ipv4" || item.Type == "ipv6" {
				return Host{}, false, fmt.Errorf("Nmap host contains an invalid IP address")
			}
			continue
		}
		if !parsed.Is4() && !parsed.Is6() {
			continue
		}
		address = parsed.Unmap()
		break
	}
	if !address.IsValid() {
		return Host{}, false, nil
	}
	host := Host{
		Address: address.String(), State: normalizedHostState(raw.Status.State),
		Scripts: normalizeScriptResults(raw.HostScripts),
	}
	seenNames := make(map[string]struct{}, len(raw.Hostnames))
	for _, item := range raw.Hostnames {
		parsed, err := target.Parse(strings.TrimSpace(item.Name))
		if err != nil || len(parsed) != 1 || parsed[0].Kind != target.KindDomain {
			continue
		}
		name := safeText(parsed[0].Host)
		if name == "" {
			continue
		}
		if _, exists := seenNames[name]; exists {
			continue
		}
		seenNames[name] = struct{}{}
		host.Hostnames = append(host.Hostnames, name)
	}
	sort.Strings(host.Hostnames)
	for _, rawPort := range raw.Ports.Ports {
		port, err := strconv.Atoi(rawPort.Port)
		if err != nil || port < 1 || port > 65535 {
			return Host{}, false, fmt.Errorf("Nmap host contains an invalid port number")
		}
		protocol := strings.ToLower(strings.TrimSpace(rawPort.Protocol))
		if protocol != "tcp" && protocol != "udp" && protocol != "sctp" {
			return Host{}, false, fmt.Errorf("Nmap host contains an unsupported transport protocol")
		}
		state := strings.ToLower(strings.TrimSpace(rawPort.State.State))
		if !validPortState(state) {
			return Host{}, false, fmt.Errorf("Nmap host contains an unsupported port state")
		}
		portRecord := Port{
			Port: port, Protocol: protocol, State: state, Reason: safeText(rawPort.State.Reason),
			Service: safeText(rawPort.Service.Name), Product: safeText(rawPort.Service.Product),
			Tunnel:  safeText(strings.ToLower(rawPort.Service.Tunnel)),
			Version: safeText(rawPort.Service.Version), ExtraInfo: safeText(rawPort.Service.ExtraInfo),
			UpstreamConfidence: safeText(rawPort.Service.Confidence),
			Scripts:            normalizeScriptResults(rawPort.Scripts),
		}
		if claim := serviceClaimFromPort(portRecord); claim != (ServiceClaim{}) {
			portRecord.ServiceClaims = []ServiceClaim{claim}
		}
		host.Ports = append(host.Ports, portRecord)
	}
	sort.Slice(host.Ports, func(i, j int) bool {
		if host.Ports[i].Port != host.Ports[j].Port {
			return host.Ports[i].Port < host.Ports[j].Port
		}
		return host.Ports[i].Protocol < host.Ports[j].Protocol
	})
	return host, true, nil
}

func normalizeScriptResults(input []wireScript) []ScriptResult {
	result := make([]ScriptResult, 0, len(input))
	for _, raw := range input {
		id := safeText(raw.ID)
		if id == "" {
			continue
		}
		result = append(result, ScriptResult{ID: id, Output: safeNmapScriptOutput(raw.Output)})
	}
	return mergeScriptResults(nil, result)
}

func safeNmapScriptOutput(value string) string {
	value = security.Redact(strings.TrimSpace(value))
	runes := []rune(value)
	if len(runes) > maxNmapScriptOutputRunes {
		return string(runes[:maxNmapScriptOutputRunes])
	}
	return value
}

func normalizedHostState(value string) string {
	state := strings.ToLower(strings.TrimSpace(value))
	if state == "up" || state == "down" {
		return state
	}
	return "unknown"
}

func validPortState(value string) bool {
	switch value {
	case "open", "closed", "filtered", "unfiltered", "open|filtered", "closed|filtered":
		return true
	default:
		return false
	}
}

func safeText(value string) string {
	value = security.Redact(strings.TrimSpace(value))
	runes := []rune(value)
	if len(runes) > maxNmapTextRunes {
		return string(runes[:maxNmapTextRunes])
	}
	return value
}

func mergeAndSortHosts(input []Host) []Host {
	byAddress := make(map[string]Host, len(input))
	for _, host := range input {
		current, exists := byAddress[host.Address]
		if !exists {
			byAddress[host.Address] = host
			continue
		}
		if current.State == "unknown" && host.State != "unknown" {
			current.State = host.State
		}
		current.Scripts = mergeScriptResults(current.Scripts, host.Scripts)
		nameSet := make(map[string]struct{}, len(current.Hostnames)+len(host.Hostnames))
		for _, name := range append(current.Hostnames, host.Hostnames...) {
			nameSet[name] = struct{}{}
		}
		current.Hostnames = current.Hostnames[:0]
		for name := range nameSet {
			current.Hostnames = append(current.Hostnames, name)
		}
		sort.Strings(current.Hostnames)
		portIndices := make(map[string]int, len(current.Ports))
		for index, port := range current.Ports {
			portIndices[portKey(port)] = index
		}
		for _, port := range host.Ports {
			key := portKey(port)
			if index, duplicate := portIndices[key]; duplicate {
				current.Ports[index].Scripts = mergeScriptResults(current.Ports[index].Scripts, port.Scripts)
				current.Ports[index].ServiceClaims = mergeServiceClaims(serviceClaimsForPort(current.Ports[index]), serviceClaimsForPort(port))
				continue
			}
			port.ServiceClaims = mergeServiceClaims(serviceClaimsForPort(port))
			portIndices[key] = len(current.Ports)
			current.Ports = append(current.Ports, port)
		}
		sort.Slice(current.Ports, func(i, j int) bool {
			if current.Ports[i].Port != current.Ports[j].Port {
				return current.Ports[i].Port < current.Ports[j].Port
			}
			return current.Ports[i].Protocol < current.Ports[j].Protocol
		})
		byAddress[host.Address] = current
	}
	addresses := make([]string, 0, len(byAddress))
	for address := range byAddress {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	result := make([]Host, 0, len(addresses))
	for _, address := range addresses {
		result = append(result, byAddress[address])
	}
	return result
}

func mergeScriptResults(left, right []ScriptResult) []ScriptResult {
	seen := make(map[string]struct{}, len(left)+len(right))
	result := make([]ScriptResult, 0, len(left)+len(right))
	for _, script := range append(append([]ScriptResult(nil), left...), right...) {
		key := script.ID + "\x00" + script.Output
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, script)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].ID != result[j].ID {
			return result[i].ID < result[j].ID
		}
		return result[i].Output < result[j].Output
	})
	return result
}

func portKey(port Port) string {
	return fmt.Sprintf("%s/%d", port.Protocol, port.Port)
}

func serviceClaimFromPort(port Port) ServiceClaim {
	return ServiceClaim{
		Service: port.Service, Tunnel: port.Tunnel, Product: port.Product,
		Version: port.Version, ExtraInfo: port.ExtraInfo, UpstreamConfidence: port.UpstreamConfidence,
	}
}

func serviceClaimsForPort(port Port) []ServiceClaim {
	if len(port.ServiceClaims) > 0 {
		return append([]ServiceClaim(nil), port.ServiceClaims...)
	}
	if claim := serviceClaimFromPort(port); claim != (ServiceClaim{}) {
		return []ServiceClaim{claim}
	}
	return nil
}

func mergeServiceClaims(groups ...[]ServiceClaim) []ServiceClaim {
	seen := make(map[ServiceClaim]struct{})
	result := make([]ServiceClaim, 0)
	for _, claims := range groups {
		for _, claim := range claims {
			if claim == (ServiceClaim{}) {
				continue
			}
			if _, exists := seen[claim]; exists {
				continue
			}
			seen[claim] = struct{}{}
			result = append(result, claim)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		left := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s", result[i].Service, result[i].Product, result[i].Version, result[i].ExtraInfo, result[i].Tunnel, result[i].UpstreamConfidence)
		right := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s", result[j].Service, result[j].Product, result[j].Version, result[j].ExtraInfo, result[j].Tunnel, result[j].UpstreamConfidence)
		return left < right
	})
	return result
}
