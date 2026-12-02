package netguard_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	policy "github.com/alessiosavi/GoGPUtils/netguard"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest/netguard"
)

func TestGuardBlocksPrivateAndSpecialRanges(t *testing.T) {
	g := &netguard.Guard{}
	blocked := []string{
		"http://127.0.0.1/admin",
		"http://10.0.0.1/",
		"http://192.168.1.10/x",
		"http://172.16.5.5/",
		"http://[::1]/",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost:8080/",
		"http://0.0.0.0/",
	}
	for _, raw := range blocked {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if err := g.CheckURL(context.Background(), u); !errors.Is(err, policy.ErrBlocked) {
			t.Errorf("CheckURL(%s) = %v, want blocked", raw, err)
		}
	}
}

func TestGuardAllowsPublicAddress(t *testing.T) {
	g := &netguard.Guard{}
	for _, ip := range []string{"1.1.1.1", "2606:4700::1111", "::ffff:8.8.8.8"} {
		address := net.JoinHostPort(ip, "443")
		u := &url.URL{Scheme: "https", Host: address}
		if err := g.CheckURL(t.Context(), u); err != nil {
			t.Errorf("CheckURL(%s) = %v, want allowed", u, err)
		}
	}
}

func TestGuardRejectsNonHTTP(t *testing.T) {
	g := &netguard.Guard{}
	for _, raw := range []string{"ftp://example.com/x", "file:///etc/passwd"} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.CheckURL(context.Background(), u); err == nil {
			t.Errorf("CheckURL(%s) = nil, want scheme error", raw)
		}
	}
}

func TestGuardBlockedSpecialRanges(t *testing.T) {
	g := &netguard.Guard{}
	blocked := []string{
		"100.64.0.1",   // 100.64.0.0/10 (CGNAT)
		"192.0.0.8",    // 192.0.0.0/24 (IETF protocol assignments)
		"192.0.2.7",    // 192.0.2.0/24 (TEST-NET-1)
		"198.18.0.1",   // 198.18.0.0/15 (benchmarking)
		"198.51.100.7", // 198.51.100.0/24 (TEST-NET-2)
		"203.0.113.7",  // 203.0.113.0/24 (TEST-NET-3)
		"240.0.0.1",    // 240.0.0.0/4 (reserved)
		"255.255.255.255",
		"64:ff9b::7f00:1", // 64:ff9b::/96 (NAT64)
		"fec0::1",         // fec0::/10 (deprecated site-local)
		"169.254.169.254", // cloud metadata (IPv4)
		"fd00:ec2::254",   // cloud metadata (IPv6)
	}
	for _, raw := range blocked {
		ip := netip.MustParseAddr(raw)
		addresses := []netip.Addr{ip}
		if ip.Is4() {
			addresses = append(addresses, netip.MustParseAddr("::ffff:"+raw))
		}
		for _, ip := range addresses {
			t.Run(ip.String(), func(t *testing.T) {
				address := net.JoinHostPort(ip.String(), "443")
				u := &url.URL{Scheme: "https", Host: address}
				if err := g.CheckURL(t.Context(), u); !errors.Is(err, policy.ErrBlocked) {
					t.Errorf("CheckURL(%s) = %v, want blocked", u, err)
				}
				if err := g.CheckDial("tcp", address); !errors.Is(err, policy.ErrBlocked) {
					t.Errorf("CheckDial(%s) = %v, want blocked", address, err)
				}
				if !netguard.IsBlocked(net.IP(ip.AsSlice())) {
					t.Errorf("IsBlocked(%s) = false, want true", ip)
				}
			})
		}
	}
	if netguard.IsBlocked(net.ParseIP("1.1.1.1")) {
		t.Error("IsBlocked(1.1.1.1) = true, want false")
	}
}

func TestIsBlockedRejectsInvalidIP(t *testing.T) {
	for _, ip := range []net.IP{nil, {1, 2, 3}} {
		if !netguard.IsBlocked(ip) {
			t.Errorf("IsBlocked(%v) = false, want true", ip)
		}
	}
}

func TestGuardBlocksExpandedPolicy(t *testing.T) {
	g := &netguard.Guard{}
	for _, ip := range []string{
		"0.0.0.1",
		"192.88.99.1",
		"192.88.99.2",
		"::ffff:0.0.0.1",
		"64:ff9b:1::1",
		"100::1",
		"100:0:0:1::1",
		"1fff::1",
		"2001::1",
		"2001:1::1",
		"2001:1::2",
		"2001:1::3",
		"2001:2::1",
		"2001:3::1",
		"2001:4:112::1",
		"2001:10::1",
		"2001:20::1",
		"2001:30::1",
		"2001:db8::1",
		"2002::1",
		"3fff::1",
		"4000::1",
		"5f00::1",
	} {
		t.Run(ip, func(t *testing.T) {
			if !netguard.IsBlocked(net.ParseIP(ip)) {
				t.Errorf("IsBlocked(%s) = false, want true", ip)
			}
			address := net.JoinHostPort(ip, "443")
			u := &url.URL{Scheme: "https", Host: address}
			if err := g.CheckURL(t.Context(), u); err == nil {
				t.Errorf("CheckURL(%s) = nil, want blocked", u)
			}
			if err := g.CheckDial("tcp", address); err == nil {
				t.Errorf("CheckDial(%s) = nil, want blocked", address)
			}
		})
	}
}

func TestGuardCheckDialBlocksResolvedTargets(t *testing.T) {
	g := &netguard.Guard{}
	if err := g.CheckDial("tcp", "127.0.0.1:80"); err == nil {
		t.Error("CheckDial(loopback) = nil, want blocked")
	}
	if err := g.CheckDial("tcp", "[::1]:443"); err == nil {
		t.Error("CheckDial(::1) = nil, want blocked")
	}
	if err := g.CheckDial("tcp", "169.254.169.254:80"); err == nil {
		t.Error("CheckDial(metadata) = nil, want blocked")
	}
	if err := g.CheckDial("tcp", "1.1.1.1:443"); err != nil {
		t.Errorf("CheckDial(public) = %v, want allowed", err)
	}
}

func TestGuardCheckDialRequiresNumericAddrPort(t *testing.T) {
	g := &netguard.Guard{}
	for _, address := range []string{
		"not-an-address", "1.1.1.1:http", "1.1.1.1:", "1.1.1.1:65536", "[1.1.1.1]:443",
	} {
		err := g.CheckDial("tcp", address)
		if err == nil || !strings.HasPrefix(err.Error(), "netguard: dial address ") || errors.Is(err, policy.ErrBlocked) {
			t.Errorf("CheckDial(%q) = %v, want dial address parse error", address, err)
		}
	}
}

func TestGuardWrapsBlockedErrors(t *testing.T) {
	g := &netguard.Guard{}
	const ip = "169.254.169.254"
	u := &url.URL{Scheme: "http", Host: ip}
	for _, tc := range []struct {
		prefix string
		err    error
	}{
		{"netguard: blocked address", g.CheckURL(t.Context(), u)},
		{"netguard: blocked dial target", g.CheckDial("tcp", net.JoinHostPort(ip, "80"))},
	} {
		var blocked *policy.BlockedError
		if !errors.Is(tc.err, policy.ErrBlocked) || !errors.As(tc.err, &blocked) ||
			blocked.Addr != netip.MustParseAddr(ip) || blocked.Reason != policy.ReasonLinkLocal ||
			!strings.HasPrefix(tc.err.Error(), tc.prefix) || !strings.Contains(tc.err.Error(), ip) {
			t.Errorf("error = %v, want %q and a link-local refusal for %s", tc.err, tc.prefix, ip)
		}
	}
}

func TestGuardWrapsHostCheckError(t *testing.T) {
	g := &netguard.Guard{}
	u := &url.URL{Scheme: "https", Host: "1.1.1.1"}
	err := g.CheckURL(nil, u)
	if !errors.Is(err, policy.ErrNilContext) || !strings.HasPrefix(err.Error(), `netguard: resolve "1.1.1.1"`) {
		t.Errorf("CheckURL with nil context = %v, want wrapped nil context error", err)
	}
}

func TestGuardRejectsScopedIPv6(t *testing.T) {
	g := &netguard.Guard{}
	address := "[2606:4700::1111%test]:443"
	u := &url.URL{Scheme: "https", Host: address}
	for _, err := range []error{g.CheckURL(t.Context(), u), g.CheckDial("tcp", address)} {
		var blocked *policy.BlockedError
		if !errors.As(err, &blocked) || blocked.Reason != policy.ReasonZone {
			t.Errorf("error = %v, want a scoped address refusal", err)
		}
	}
}
