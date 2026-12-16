package database

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"syscall"
	"time"

	"github.com/mtariq99/retrievion/internal/errs"
)

var databaseBlockedCIDRs = mustParseDatabaseCIDRs(
	"0.0.0.0/8",
	"100.64.0.0/10",
	"192.0.0.0/24",
	"198.18.0.0/15",
	"240.0.0.0/4",
	"64:ff9b::/96",
	"fc00::/7",
	"192.0.2.0/24",    // TEST-NET-1
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"192.88.99.0/24",  // Deprecated 6to4 relay
	"2001:db8::/32",   // IPv6 documentation
	"64:ff9b:1::/48",  // Local-use NAT64
)

type databaseIPResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

type systemDatabaseIPResolver struct{}

func (systemDatabaseIPResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

func mustParseDatabaseCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))

	for _, cidr := range cidrs {
		_, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		out = append(out, ipNet)
	}

	return out
}

func isBlockedDatabaseIP(ip net.IP) bool {
	if ip == nil {
		return true
	}

	ip = ip.To16()
	if ip == nil {
		return true
	}

	if ip4 := net.IP(ip).To4(); ip4 != nil {
		ip = ip4
	}

	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || !ip.IsGlobalUnicast() {
		return true
	}

	for _, network := range databaseBlockedCIDRs {
		if network.Contains(ip) {
			return true
		}
	}

	return false
}

func safeDatabaseDialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	return safeDatabaseDialContextWithResolver(
		ctx,
		network,
		address,
		systemDatabaseIPResolver{},
	)
}

func safeDatabaseDialContextWithResolver(
	ctx context.Context,
	network string,
	address string,
	resolver databaseIPResolver,
) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("database: unsupported network %q", network)
	}

	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid database address", errs.ErrBlockedAddress)
	}

	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return nil, fmt.Errorf("database: invalid port")
	}

	if host == "" {
		return nil, fmt.Errorf("database: empty hostname")
	}

	var addresses []net.IPAddr

	if ip := net.ParseIP(host); ip != nil {
		addresses = []net.IPAddr{{IP: ip}}
	} else {
		addresses, err = resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("database: resolve host: %w", err)
		}
	}

	if len(addresses) == 0 {
		return nil, fmt.Errorf("database: hostname resolved to no addresses")
	}
	for _, address := range addresses {
		if isBlockedDatabaseIP(address.IP) {
			return nil, fmt.Errorf(
				"%w: database destination is not allowed",
				errs.ErrBlockedAddress,
			)
		}
	}
	allowedIPs := make(map[string]struct{}, len(addresses))
	for _, resolved := range addresses {
		allowedIPs[normalizedDatabaseIP(resolved.IP)] = struct{}{}
	}

	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			actualHost, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf(
					"%w: invalid socket destination",
					errs.ErrBlockedAddress,
				)
			}

			actualIP := net.ParseIP(actualHost)
			if actualIP == nil || isBlockedDatabaseIP(actualIP) {
				return fmt.Errorf(
					"%w: blocked socket destination",
					errs.ErrBlockedAddress,
				)
			}

			if _, ok := allowedIPs[normalizedDatabaseIP(actualIP)]; !ok {
				return fmt.Errorf("%w: socket destination was not validated", errs.ErrBlockedAddress)
			}

			return nil
		},
	}

	var lastErr error

	for _, resolved := range addresses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if network == "tcp4" && resolved.IP.To4() == nil {
			continue
		}

		if network == "tcp6" && resolved.IP.To4() != nil {
			continue
		}

		target := net.JoinHostPort(resolved.IP.String(), port)

		conn, err := dialer.DialContext(ctx, network, target)
		if err == nil {
			return conn, nil
		}

		lastErr = err
	}

	if lastErr != nil {
		return nil, fmt.Errorf("database: connect to validated destination: %w", lastErr)
	}

	return nil, fmt.Errorf("database: no compatible destination addresses")
}

func normalizedDatabaseIP(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	return ip.To16().String()
}
