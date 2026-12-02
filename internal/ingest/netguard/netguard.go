// Package netguard is the SSRF boundary for URL ingestion. It checks hosts
// before the initial request and each redirect. The dial-time check covers
// direct connections and the connection to a configured proxy. The proxy
// resolves and connects to the target when one is configured.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"

	policy "github.com/alessiosavi/GoGPUtils/netguard"
)

// Guard checks URLs against the blocked address ranges.
type Guard struct{}

// CheckURL validates the URL and checks every address for its host.
// IP literals are checked directly without DNS.
func (g *Guard) CheckURL(ctx context.Context, u *url.URL) error {
	if u == nil {
		return errors.New("netguard: nil url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("netguard: scheme %q not allowed", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("netguard: url without host")
	}
	_, err := policy.CheckHost(ctx, nil, host, nil)
	if errors.Is(err, policy.ErrBlocked) {
		return fmt.Errorf("netguard: blocked address: %w", err)
	}
	if err != nil {
		return fmt.Errorf("netguard: resolve %q: %w", host, err)
	}
	return nil
}

// CheckDial validates the resolved peer address (host:port) before connecting.
func (g *Guard) CheckDial(_, address string) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("netguard: dial address %q: %w", address, err)
	}
	if err := policy.Check(target.Addr()); err != nil {
		return fmt.Errorf("netguard: blocked dial target: %w", err)
	}
	return nil
}

// IsBlocked reports whether the address policy refuses ip.
func IsBlocked(ip net.IP) bool {
	// An invalid slice yields a zero address, which the policy refuses.
	addr, _ := netip.AddrFromSlice(ip)
	return policy.Check(addr.Unmap()) != nil
}
