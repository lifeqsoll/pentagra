package target

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseDomainAndURL(t *testing.T) {
	targets, err := Parse("Example.ORG., https://bücher.example:8443/private?token=do-not-keep")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("got %d targets, want 2: %#v", len(targets), targets)
	}
	if targets[0].Kind != KindDomain || targets[0].Host != "example.org" {
		t.Errorf("bare domain = %#v", targets[0])
	}
	if targets[1].Kind != KindDomain || targets[1].Host != "xn--bcher-kva.example" || targets[1].Scheme != "https" || targets[1].Port != 8443 {
		t.Errorf("URL should normalize IDN and retain only its endpoint: %#v", targets[1])
	}
	if strings.Contains(fmt.Sprint(targets), "do-not-keep") || strings.Contains(fmt.Sprint(targets), "/private") {
		t.Fatalf("URL path or query leaked into parsed target: %#v", targets)
	}
}

func TestParseIPAndCIDR(t *testing.T) {
	targets, err := Parse("192.0.2.10, [2001:db8::1], 192.0.2.0/28, 2001:db8::/64")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 4 {
		t.Fatalf("got %d targets, want 4: %#v", len(targets), targets)
	}
	want := []struct {
		kind Kind
		host string
	}{
		{KindAddress, "192.0.2.10"},
		{KindAddress, "2001:db8::1"},
		{KindNetwork, "192.0.2.0/28"},
		{KindNetwork, "2001:db8::/64"},
	}
	for i, expected := range want {
		if targets[i].Kind != expected.kind || targets[i].Host != expected.host {
			t.Errorf("target[%d] = %#v, want kind=%s host=%s", i, targets[i], expected.kind, expected.host)
		}
	}
}

func TestParseListAndDeduplicate(t *testing.T) {
	targets, err := Parse("a.example\nA.EXAMPLE.,127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("duplicate normalized target was not removed: %#v", targets)
	}
	if targets[1].Host != "127.0.0.1" || targets[1].Port != 8080 {
		t.Errorf("host:port did not normalize: %#v", targets[1])
	}
}

func TestParseAcceptsLocalSentinel(t *testing.T) {
	targets, err := Parse("local")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Kind != KindLocal {
		t.Fatalf("local target = %#v", targets)
	}
}

func TestParseRejectsUnsafeURLParts(t *testing.T) {
	for _, input := range []string{
		"https://user:password@example.org/",
		"ftp://example.org/",
		"https://example.org:99999/",
		"https://example.org:abc/",
	} {
		if _, err := Parse(input); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", input)
		} else if strings.Contains(err.Error(), "password") {
			t.Errorf("error leaked URL userinfo: %v", err)
		}
	}
}

func TestParseRejectsInvalidTargets(t *testing.T) {
	for _, input := range []string{"", "*.example.org", "999.999.999.999", "//example.org", "-bad.example"} {
		if _, err := Parse(input); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", input)
		}
	}
}

func TestParseBoundsTargetCount(t *testing.T) {
	var input strings.Builder
	for i := 0; i < MaxTargets+1; i++ {
		if i > 0 {
			input.WriteByte(',')
		}
		fmt.Fprintf(&input, "host-%d.example", i)
	}
	if _, err := Parse(input.String()); err == nil {
		t.Fatal("Parse() accepted more than MaxTargets")
	}
}
