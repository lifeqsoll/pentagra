package proxyvpn

// CoreToolIDs is the fixed, intentionally small set of core binaries checked
// by the local Proxy/VPN inventory profile. It returns a copy so callers
// cannot mutate the package's selection policy.
func CoreToolIDs() []string {
	return []string{
		"xray-core",
		"sing-box",
		"hysteria",
		"wireguard-tools",
		"amneziawg-tools",
		"openvpn-tools",
	}
}

// CoreBinaryStatus is the sanitized subset of Tool Manager status that may be
// persisted in a Proxy/VPN report. Executable paths and command output are
// deliberately excluded.
type CoreBinaryStatus struct {
	ToolID  string `json:"tool_id"`
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
}
