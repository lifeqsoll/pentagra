package autodetect

import (
	"context"
	"net"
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
