package autodetect

import (
	"context"
	"net"
	"net/netip"
	"time"

	"penta/internal/scope"
)

type Resolver interface {
	LookupIP(ctx context.Context, network, host string) ([]net.IP, error)
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupNS(ctx context.Context, host string) ([]*net.NS, error)
	LookupMX(ctx context.Context, host string) ([]*net.MX, error)
}

// Authorizer is implemented by scope.Scope and permits isolated tests to
// observe that every network action receives its own authorization check.
type Authorizer interface {
	Authorize(scope.Request) error
}

type Pacer interface {
	Wait(context.Context) error
}

type DNSStatus string

const (
	DNSStatusComplete DNSStatus = "complete"
	DNSStatusPartial  DNSStatus = "partial"
	DNSStatusUnknown  DNSStatus = "unknown"
	DNSStatusDenied   DNSStatus = "denied"
)

type DNSRecord struct {
	Type   string   `json:"type"`
	Values []string `json:"values,omitempty"`
	Error  string   `json:"error,omitempty"`
}

type DNSObservation struct {
	Host        string      `json:"host"`
	Status      DNSStatus   `json:"status"`
	Records     []DNSRecord `json:"records"`
	CollectedAt time.Time   `json:"collected_at"`
}

type ProbeStatus string

const (
	ProbeStatusComplete    ProbeStatus = "complete"
	ProbeStatusDenied      ProbeStatus = "denied"
	ProbeStatusUnavailable ProbeStatus = "unavailable"
)

type TLSObservation struct {
	Target      string      `json:"target"`
	Address     string      `json:"address"`
	Port        int         `json:"port"`
	Status      ProbeStatus `json:"status"`
	Verified    bool        `json:"verified"`
	VerifyError string      `json:"verify_error,omitempty"`
	Protocol    string      `json:"protocol,omitempty"`
	CipherSuite string      `json:"cipher_suite,omitempty"`
	CommonName  string      `json:"common_name,omitempty"`
	Issuer      string      `json:"issuer,omitempty"`
	DNSNames    []string    `json:"dns_names,omitempty"`
	IPAddresses []string    `json:"ip_addresses,omitempty"`
	NotBefore   time.Time   `json:"not_before,omitempty"`
	NotAfter    time.Time   `json:"not_after,omitempty"`
	CollectedAt time.Time   `json:"collected_at"`
	Error       string      `json:"error,omitempty"`
}

type HTTPObservation struct {
	Target      string            `json:"target"`
	Address     string            `json:"address"`
	Scheme      string            `json:"scheme"`
	Port        int               `json:"port"`
	Method      string            `json:"method"`
	Status      ProbeStatus       `json:"status"`
	StatusCode  int               `json:"status_code,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	RedirectURL string            `json:"redirect_url,omitempty"`
	TLS         *TLSObservation   `json:"tls,omitempty"`
	CollectedAt time.Time         `json:"collected_at"`
	Error       string            `json:"error,omitempty"`
}

func ipString(address netip.Addr) string {
	if !address.IsValid() {
		return ""
	}
	return address.Unmap().String()
}
