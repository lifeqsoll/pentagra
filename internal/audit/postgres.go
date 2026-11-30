package audit

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"time"

	"penta/internal/autodetect"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	defaultPostgresPort = 5432
	maxPostgresTargets  = 4
	postgresTimeout     = 3 * time.Second
	postgresPacing      = time.Second
	postgresSSLCode     = uint32(80877103)
)

type IPResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

type ContextDialer interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}

type PostgresObservation struct {
	Target      string    `json:"target"`
	Address     string    `json:"address"`
	Port        int       `json:"port"`
	Capability  string    `json:"tls_capability"`
	Status      string    `json:"status"`
	Collected   time.Time `json:"collected_at"`
	Error       string    `json:"error,omitempty"`
	Limitations []string  `json:"limitations,omitempty"`
}

// PostgresProbe sends one PostgreSQL SSLRequest to each explicitly authorized
// endpoint. It never sends a startup packet or follows up after the one-byte
// server response.
type PostgresProbe struct {
	Resolver IPResolver
	Dialer   ContextDialer
	Timeout  time.Duration
	Pacer    autodetect.Pacer
	Now      func() time.Time
}

func (p PostgresProbe) Check(ctx context.Context, endpoint target.Target, authorized scope.Scope) ([]PostgresObservation, error) {
	if !endpoint.Networkable() {
		return nil, fmt.Errorf("PostgreSQL capability check requires one domain or IP target; CIDR and local targets are unsupported")
	}
	port := endpoint.Port
	if port == 0 {
		port = defaultPostgresPort
	}
	if err := authorized.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scope: %w", err)
	}
	if !authorized.Engagement.Authorized {
		return nil, fmt.Errorf("scope engagement is not marked authorized")
	}

	addresses, err := p.resolve(ctx, endpoint, authorized)
	if err != nil {
		return nil, err
	}
	addressLimitMessage := ""
	if len(addresses) > maxPostgresTargets {
		resolvedCount := len(addresses)
		addresses = addresses[:maxPostgresTargets]
		addressLimitMessage = fmt.Sprintf("PostgreSQL checks were limited to %d of %d resolved addresses.", maxPostgresTargets, resolvedCount)
	}
	observations := make([]PostgresObservation, 0, len(addresses))
	pacer := p.Pacer
	if pacer == nil {
		pacer = &autodetect.IntervalPacer{Interval: postgresPacing}
	}
	for _, address := range addresses {
		if err := ctx.Err(); err != nil {
			return observations, fmt.Errorf("PostgreSQL probe canceled: %w", err)
		}
		address = address.Unmap()
		if err := p.authorize(authorized, endpoint.Host, address, port); err != nil {
			return observations, err
		}
		if err := pacer.Wait(ctx); err != nil {
			return observations, fmt.Errorf("PostgreSQL probe canceled while pacing: %w", err)
		}
		if err := p.authorize(authorized, endpoint.Host, address, port); err != nil {
			return observations, err
		}
		observation := PostgresObservation{
			Target: endpoint.Host, Address: address.String(), Port: port,
			Capability: "unknown", Status: "unavailable", Collected: p.now().UTC(),
		}
		if addressLimitMessage != "" {
			observation.Limitations = []string{addressLimitMessage}
		}
		probeCtx, cancel := context.WithTimeout(ctx, p.timeout())
		connection, dialErr := p.dialer().DialContext(probeCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		if dialErr != nil {
			observation.Error = safeError(dialErr)
			cancel()
			observations = append(observations, observation)
			continue
		}
		if err := ctx.Err(); err != nil {
			_ = connection.Close()
			cancel()
			return observations, fmt.Errorf("PostgreSQL probe canceled: %w", err)
		}
		deadline, _ := probeCtx.Deadline()
		if err := connection.SetDeadline(deadline); err != nil {
			_ = connection.Close()
			cancel()
			observation.Error = safeError(err)
			observations = append(observations, observation)
			continue
		}
		request := make([]byte, 8)
		binary.BigEndian.PutUint32(request[:4], 8)
		binary.BigEndian.PutUint32(request[4:], postgresSSLCode)
		if err := writeFull(connection, request); err != nil {
			observation.Error = safeError(err)
		} else {
			var response [1]byte
			if _, err := io.ReadFull(connection, response[:]); err != nil {
				observation.Error = safeError(err)
			} else {
				observation.Status = "complete"
				switch response[0] {
				case 'S':
					observation.Capability = "supported"
				case 'N':
					observation.Capability = "unsupported"
				default:
					observation.Error = "server returned an unrecognized SSLRequest response"
				}
			}
		}
		_ = connection.Close()
		cancel()
		observations = append(observations, observation)
	}
	return observations, nil
}

func (p PostgresProbe) resolve(ctx context.Context, endpoint target.Target, authorized scope.Scope) ([]netip.Addr, error) {
	if endpoint.Kind == target.KindAddress {
		address, err := netip.ParseAddr(endpoint.Host)
		if err != nil {
			return nil, fmt.Errorf("invalid PostgreSQL IP target")
		}
		if address.IsUnspecified() || address.IsMulticast() {
			return nil, fmt.Errorf("PostgreSQL target IP address is not usable")
		}
		return []netip.Addr{address.Unmap()}, nil
	}
	if err := authorized.Authorize(scope.Request{Host: endpoint.Host, Action: scope.ActionPassive, Category: "dns", HostsRequested: 1}); err != nil {
		return nil, fmt.Errorf("authorize PostgreSQL target resolution: %w", err)
	}
	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	resolveCtx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	answers, err := resolver.LookupIPAddr(resolveCtx, endpoint.Host)
	if err != nil {
		return nil, fmt.Errorf("resolve PostgreSQL target: %s", safeError(err))
	}
	addresses := make([]netip.Addr, 0, len(answers))
	for _, answer := range answers {
		address, ok := netip.AddrFromSlice(answer.IP)
		if !ok || !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
			continue
		}
		addresses = append(addresses, address.Unmap())
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Compare(addresses[j]) < 0 })
	unique := addresses[:0]
	for _, address := range addresses {
		if len(unique) == 0 || unique[len(unique)-1] != address {
			unique = append(unique, address)
		}
	}
	if len(unique) == 0 {
		return nil, fmt.Errorf("PostgreSQL target resolved to no usable IP addresses")
	}
	return unique, nil
}

func (p PostgresProbe) authorize(authorized scope.Scope, host string, address netip.Addr, port int) error {
	for _, candidate := range []string{host, address.String()} {
		if err := authorized.Authorize(scope.Request{
			Host: candidate, Port: port, Action: scope.ActionActive,
			Category: "postgresql", Method: "PG_SSL_REQUEST",
			Rate: 1, Concurrency: 1, HostsRequested: 1,
		}); err != nil {
			return fmt.Errorf("authorize PostgreSQL SSLRequest: %w", err)
		}
	}
	return nil
}

func (p PostgresProbe) timeout() time.Duration {
	if p.Timeout <= 0 || p.Timeout > postgresTimeout {
		return postgresTimeout
	}
	return p.Timeout
}

func (p PostgresProbe) dialer() ContextDialer {
	if p.Dialer != nil {
		return p.Dialer
	}
	return &net.Dialer{Timeout: p.timeout()}
}

func (p PostgresProbe) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func writeFull(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func safeError(err error) string {
	if err == nil {
		return ""
	}
	message := security.Redact(err.Error())
	if len(message) > 256 {
		message = message[:256]
	}
	return message
}
