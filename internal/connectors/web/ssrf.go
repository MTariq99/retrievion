package web

import (
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/mtariq99/retrievion/internal/errs"
)

var blockedCIDRs = mustParseCIDRs(
	"0.0.0.0/8",       // "this" network
	"100.64.0.0/10",   // carrier-grade NAT
	"192.0.0.0/24",    // IETF protocol assignments
	"198.18.0.0/15",   // benchmarking
	"240.0.0.0/4",     // reserved
	"64:ff9b::/96",    // NAT64
	"fc00::/7",        // IPv6 unique local
	"192.0.2.0/24",    // TEST-NET-1
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"192.88.99.0/24",  // Deprecated 6to4 relay
	"2001:db8::/32",   // IPv6 documentation
	"64:ff9b:1::/48",  // Local-use NAT64
)

func mustParseCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		out = append(out, ipnet)
	}
	return out
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, n := range blockedCIDRs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func NewSafeClient(timeout time.Duration, maxRedirects int, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			if allowPrivate {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: %v", errs.ErrBlockedAddress, err)
			}
			if isBlockedIP(net.ParseIP(host)) {
				return fmt.Errorf("%w: %s", errs.ErrBlockedAddress, host)
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		DisableCompression:    false,
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("web: stopped after %d redirects", maxRedirects)
			}
			return validateScheme(req.URL.Scheme)
		},
	}
}

func validateScheme(s string) error {
	if s != "http" && s != "https" {
		return fmt.Errorf("web: unsupported scheme %q", s)
	}
	return nil
}
