package scope

import "time"

type Scope struct {
	Engagement Engagement `yaml:"engagement"`
	Targets    Targets    `yaml:"targets"`
	Exclusions Exclusions `yaml:"exclusions"`
	Policy     Policy     `yaml:"policy"`
}

type Engagement struct {
	Name       string `yaml:"name"`
	Authorized bool   `yaml:"authorized"`
	ExpiresAt  string `yaml:"expires_at"`
}

type Targets struct {
	Domains []string `yaml:"domains"`
	IPs     []string `yaml:"ips"`
	CIDRs   []string `yaml:"cidrs"`
}

type Exclusions struct {
	Domains []string `yaml:"domains"`
	IPs     []string `yaml:"ips"`
	CIDRs   []string `yaml:"cidrs"`
	Ports   []int    `yaml:"ports"`
}

type Policy struct {
	Passive            bool         `yaml:"passive"`
	ActiveScanning     bool         `yaml:"active_scanning"`
	AuthenticatedAudit bool         `yaml:"authenticated_audit"`
	SubdomainDiscovery bool         `yaml:"subdomain_discovery"`
	AllowPost          bool         `yaml:"allow_post"`
	Exploitation       bool         `yaml:"exploitation"`
	DoS                bool         `yaml:"dos"`
	CredentialAttacks  bool         `yaml:"credential_attacks"`
	MaxRate            int          `yaml:"max_rate"`
	MaxConcurrency     int          `yaml:"max_concurrency"`
	MaxHosts           int          `yaml:"max_hosts"`
	AllowedPorts       []int        `yaml:"allowed_ports"`
	AllowedMethods     []string     `yaml:"allowed_methods"`
	AllowedCategories  []string     `yaml:"allowed_categories"`
	TimeWindows        []TimeWindow `yaml:"time_windows"`
}

type TimeWindow struct {
	Start string `yaml:"start"`
	End   string `yaml:"end"`
}

type Action string

const (
	ActionPassive       Action = "passive"
	ActionActive        Action = "active"
	ActionAuthenticated Action = "authenticated"
	ActionConfigRead    Action = "config_read"
)

type Request struct {
	Host           string
	Port           int
	Action         Action
	Category       string
	Method         string
	ConfirmPost    bool
	Rate           int
	Concurrency    int
	HostsRequested int
	At             time.Time
}

type DeniedError struct {
	Host   string
	Reason string
}

func (e *DeniedError) Error() string {
	if e.Host == "" {
		return "scope denied: " + e.Reason
	}
	return "scope denied for " + e.Host + ": " + e.Reason
}
