package audit

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"penta/internal/scope"
	"penta/internal/target"
)

func TestPostgresProbeSendsOnlySSLRequestAndRecordsResponse(t *testing.T) {
	for _, response := range []byte{'S', 'N'} {
		t.Run(string(response), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			serverErr := make(chan error, 1)
			go func() {
				connection, acceptErr := listener.Accept()
				if acceptErr != nil {
					serverErr <- acceptErr
					return
				}
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
				request := make([]byte, 8)
				if _, readErr := io.ReadFull(connection, request); readErr != nil {
					serverErr <- readErr
					return
				}
				if want := []byte{0, 0, 0, 8, 4, 210, 22, 47}; !bytes.Equal(request, want) {
					serverErr <- fmt.Errorf("request = %v, want only SSLRequest %v", request, want)
					return
				}
				if _, writeErr := connection.Write([]byte{response}); writeErr != nil {
					serverErr <- writeErr
					return
				}
				var extra [1]byte
				n, readErr := connection.Read(extra[:])
				if n != 0 || readErr == nil {
					serverErr <- fmt.Errorf("unexpected follow-up protocol data: n=%d err=%v", n, readErr)
					return
				}
				if ne, ok := readErr.(net.Error); ok && ne.Timeout() {
					serverErr <- fmt.Errorf("client did not close after the one-byte response")
					return
				}
				serverErr <- nil
			}()
			port := listener.Addr().(*net.TCPAddr).Port
			targets, err := target.Parse("127.0.0.1:" + strconv.Itoa(port))
			if err != nil {
				t.Fatal(err)
			}
			observations, err := (PostgresProbe{}).Check(context.Background(), targets[0], postgresScope(port))
			if err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			if len(observations) != 1 {
				t.Fatalf("observations = %#v, want one endpoint", observations)
			}
			wantCapability := "supported"
			if response == 'N' {
				wantCapability = "unsupported"
			}
			if observations[0].Capability != wantCapability {
				t.Fatalf("Capability = %q, want %q", observations[0].Capability, wantCapability)
			}
			if err := <-serverErr; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPostgresProbeDoesNotDialWhenScopeDenies(t *testing.T) {
	probe := PostgresProbe{Dialer: dialerFunc(func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("DialContext called for out-of-scope target")
		return nil, nil
	})}
	targets, err := target.Parse("127.0.0.1:5432")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Check(context.Background(), targets[0], postgresScope(5433)); err == nil {
		t.Fatal("Check() accepted a port outside scope")
	}
}

func TestPostgresProbeRejectsCIDR(t *testing.T) {
	targets, err := target.Parse("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (PostgresProbe{}).Check(context.Background(), targets[0], postgresScope(5432)); err == nil {
		t.Fatal("Check() accepted CIDR target expansion")
	}
}

func postgresScope(port int) scope.Scope {
	return scope.Scope{
		Engagement: scope.Engagement{Name: "loopback test", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{port}, AllowedMethods: []string{"PG_SSL_REQUEST"}, AllowedCategories: []string{"postgresql"},
		},
	}
}

type dialerFunc func(context.Context, string, string) (net.Conn, error)

func (fn dialerFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return fn(ctx, network, address)
}
