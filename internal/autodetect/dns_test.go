package autodetect

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"penta/internal/scope"
)

type fakeResolver struct {
	calls       []string
	hosts       []string
	ips         []net.IP
	cname       string
	ns          []*net.NS
	mx          []*net.MX
	errorOnCall map[string]error
}

func (r *fakeResolver) LookupIP(_ context.Context, network, host string) ([]net.IP, error) {
	r.calls = append(r.calls, network)
	r.hosts = append(r.hosts, host)
	if err := r.errorOnCall[network]; err != nil {
		return nil, err
	}
	if network == "ip4" {
		var result []net.IP
		for _, ip := range r.ips {
			if ip.To4() != nil {
				result = append(result, ip)
			}
		}
		return result, nil
	}
	var result []net.IP
	for _, ip := range r.ips {
		if ip.To4() == nil {
			result = append(result, ip)
		}
	}
	return result, nil
}

func (r *fakeResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	r.calls = append(r.calls, "cname")
	r.hosts = append(r.hosts, host)
	if err := r.errorOnCall["cname"]; err != nil {
		return "", err
	}
	return r.cname, nil
}

func (r *fakeResolver) LookupNS(_ context.Context, host string) ([]*net.NS, error) {
	r.calls = append(r.calls, "ns")
	r.hosts = append(r.hosts, host)
	if err := r.errorOnCall["ns"]; err != nil {
		return nil, err
	}
	return r.ns, nil
}

func (r *fakeResolver) LookupMX(_ context.Context, host string) ([]*net.MX, error) {
	r.calls = append(r.calls, "mx")
	r.hosts = append(r.hosts, host)
	if err := r.errorOnCall["mx"]; err != nil {
		return nil, err
	}
	return r.mx, nil
}

type fakeAuthorizer struct {
	requests []scope.Request
	denyAt   int
}

func (a *fakeAuthorizer) Authorize(request scope.Request) error {
	a.requests = append(a.requests, request)
	if a.denyAt > 0 && len(a.requests) == a.denyAt {
		return errors.New("scope denied for test")
	}
	return nil
}

func TestDNSCollectsAndSortsAllowedRecords(t *testing.T) {
	resolver := &fakeResolver{
		ips:   []net.IP{net.ParseIP("2001:db8::2"), net.ParseIP("192.0.2.20"), net.ParseIP("192.0.2.10")},
		cname: "Edge.Example.NET.",
		ns:    []*net.NS{{Host: "ns2.example.net."}, {Host: "ns1.example.net."}},
		mx:    []*net.MX{{Host: "mail.example.net.", Pref: 20}, {Host: "mx.example.net.", Pref: 10}},
	}
	authorizer := &fakeAuthorizer{}
	collectedAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	collector := DNSCollector{
		Resolver: resolver, Authorizer: authorizer,
		Now: func() time.Time { return collectedAt },
	}
	got := collector.Collect(context.Background(), "example.org")
	if got.Status != DNSStatusComplete || !got.CollectedAt.Equal(collectedAt) {
		t.Fatalf("DNS observation status/time = %q/%v", got.Status, got.CollectedAt)
	}
	if len(got.Records) != 5 {
		t.Fatalf("got %d DNS record groups, want 5: %#v", len(got.Records), got.Records)
	}
	if got.Records[0].Type != "A" || !reflect.DeepEqual(got.Records[0].Values, []string{"192.0.2.10", "192.0.2.20"}) {
		t.Errorf("A values were not canonical and sorted: %#v", got.Records[0])
	}
	if got.Records[1].Type != "AAAA" || !reflect.DeepEqual(got.Records[1].Values, []string{"2001:db8::2"}) {
		t.Errorf("AAAA values = %#v", got.Records[1])
	}
	if got.Records[2].Values[0] != "edge.example.net" {
		t.Errorf("CNAME was not normalized: %#v", got.Records[2])
	}
	if !reflect.DeepEqual(resolver.calls, []string{"ip4", "ip6", "cname", "ns", "mx"}) {
		t.Errorf("resolver calls = %#v", resolver.calls)
	}
	if len(authorizer.requests) != len(resolver.calls) {
		t.Fatalf("each DNS operation must be authorized: requests=%d calls=%d", len(authorizer.requests), len(resolver.calls))
	}
	for _, request := range authorizer.requests {
		if request.Host != "example.org" || request.Action != scope.ActionPassive || request.Category != "dns" {
			t.Errorf("unexpected DNS authorization request: %#v", request)
		}
	}
}

func TestDNSChecksScopeBeforeEveryQuery(t *testing.T) {
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("192.0.2.1")}, cname: "edge.example"}
	authorizer := &fakeAuthorizer{denyAt: 4}
	got := (DNSCollector{Resolver: resolver, Authorizer: authorizer}).Collect(context.Background(), "example.org")
	if got.Status != DNSStatusDenied {
		t.Fatalf("status = %q, want denied", got.Status)
	}
	if len(authorizer.requests) != 4 || len(resolver.calls) != 3 {
		t.Fatalf("denial must happen before query 4: requests=%d calls=%d", len(authorizer.requests), len(resolver.calls))
	}
}

func TestDNSDenialPreventsResolverCall(t *testing.T) {
	resolver := &fakeResolver{}
	authorizer := &fakeAuthorizer{denyAt: 1}
	got := (DNSCollector{Resolver: resolver, Authorizer: authorizer}).Collect(context.Background(), "outside.example")
	if got.Status != DNSStatusDenied || len(resolver.calls) != 0 {
		t.Fatalf("denied DNS must not call resolver: status=%q calls=%v", got.Status, resolver.calls)
	}
}

func TestDNSFailuresRemainUnknown(t *testing.T) {
	resolver := &fakeResolver{errorOnCall: map[string]error{
		"ip4": errors.New("no records"), "ip6": errors.New("no records"),
		"cname": errors.New("no records"), "ns": errors.New("no records"), "mx": errors.New("no records"),
	}}
	got := (DNSCollector{Resolver: resolver, Authorizer: &fakeAuthorizer{}}).Collect(context.Background(), "unknown.example")
	if got.Status != DNSStatusUnknown {
		t.Fatalf("status = %q, want unknown", got.Status)
	}
	for _, record := range got.Records {
		if len(record.Values) != 0 || record.Error == "" {
			t.Errorf("failed lookup should be an empty unknown observation: %#v", record)
		}
	}
}

func TestDNSDoesNotQueryTXT(t *testing.T) {
	resolver := &fakeResolver{}
	_ = (DNSCollector{Resolver: resolver, Authorizer: &fakeAuthorizer{}}).Collect(context.Background(), "example.org")
	for _, call := range resolver.calls {
		if strings.EqualFold(call, "txt") {
			t.Fatal("DNS collector queried TXT records")
		}
	}
}
