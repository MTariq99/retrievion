package database

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/mtariq99/retrievion/internal/errs"
)

func TestIsBlockedDatabaseIP(t *testing.T) {
	tests := []struct {
		name string
		ip   string
		want bool
	}{
		// Invalid addresses.
		{
			name: "nil IP",
			ip:   "",
			want: true,
		},
		{
			name: "invalid IP",
			ip:   "not-an-ip",
			want: true,
		},

		// IPv4 blocked addresses.
		{
			name: "loopback IPv4",
			ip:   "127.0.0.1",
			want: true,
		},
		{
			name: "private IPv4 10/8",
			ip:   "10.0.0.1",
			want: true,
		},
		{
			name: "private IPv4 172.16/12",
			ip:   "172.16.0.1",
			want: true,
		},
		{
			name: "private IPv4 192.168/16",
			ip:   "192.168.1.1",
			want: true,
		},
		{
			name: "link-local IPv4",
			ip:   "169.254.1.1",
			want: true,
		},
		{
			name: "carrier-grade NAT",
			ip:   "100.64.0.1",
			want: true,
		},
		{
			name: "benchmarking IPv4",
			ip:   "198.18.0.1",
			want: true,
		},
		{
			name: "reserved IPv4",
			ip:   "240.0.0.1",
			want: true,
		},
		{
			name: "unspecified IPv4",
			ip:   "0.0.0.0",
			want: true,
		},
		{
			name: "multicast IPv4",
			ip:   "224.0.0.1",
			want: true,
		},

		// IPv6 blocked addresses.
		{
			name: "loopback IPv6",
			ip:   "::1",
			want: true,
		},
		{
			name: "unspecified IPv6",
			ip:   "::",
			want: true,
		},
		{
			name: "unique local IPv6",
			ip:   "fd00::1",
			want: true,
		},
		{
			name: "link-local IPv6",
			ip:   "fe80::1",
			want: true,
		},
		{
			name: "multicast IPv6",
			ip:   "ff02::1",
			want: true,
		},
		{
			name: "NAT64 IPv6",
			ip:   "64:ff9b::192.0.2.1",
			want: true,
		},

		// IPv4-mapped IPv6.
		{
			name: "IPv4 mapped loopback",
			ip:   "::ffff:127.0.0.1",
			want: true,
		},
		{
			name: "IPv4 mapped private address",
			ip:   "::ffff:192.168.1.1",
			want: true,
		},

		// Public addresses.
		{
			name: "public IPv4",
			ip:   "8.8.8.8",
			want: false,
		},
		{
			name: "public IPv6",
			ip:   "2606:4700:4700::1111",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ip net.IP

			if tt.ip != "" {
				ip = net.ParseIP(tt.ip)
			}

			got := isBlockedDatabaseIP(ip)

			if got != tt.want {
				t.Errorf(
					"isBlockedDatabaseIP(%q) = %v, want %v",
					tt.ip,
					got,
					tt.want,
				)
			}
		})
	}
}

func TestSafeDatabaseDialContextRejectsInvalidNetwork(t *testing.T) {
	_, err := safeDatabaseDialContext(
		context.Background(),
		"udp",
		"8.8.8.8:5432",
	)

	if err == nil {
		t.Fatal("expected unsupported network error")
	}
}

func TestSafeDatabaseDialContextRejectsInvalidAddress(t *testing.T) {
	tests := []struct {
		name    string
		network string
		address string
	}{
		{
			name:    "missing port",
			network: "tcp",
			address: "8.8.8.8",
		},
		{
			name:    "invalid port",
			network: "tcp",
			address: "8.8.8.8:invalid",
		},
		{
			name:    "port zero",
			network: "tcp",
			address: "8.8.8.8:0",
		},
		{
			name:    "port out of range",
			network: "tcp",
			address: "8.8.8.8:65536",
		},
		{
			name:    "empty hostname",
			network: "tcp",
			address: ":5432",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := safeDatabaseDialContext(
				context.Background(),
				tt.network,
				tt.address,
			)

			if conn != nil {
				conn.Close()
				t.Fatal("expected no connection")
			}

			if err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestSafeDatabaseDialContextRejectsBlockedIP(t *testing.T) {
	tests := []string{
		"127.0.0.1:5432",
		"10.0.0.1:5432",
		"192.168.1.1:5432",
		"169.254.169.254:5432",
		"[::1]:5432",
		"[fd00::1]:5432",
	}

	for _, address := range tests {
		t.Run(address, func(t *testing.T) {
			conn, err := safeDatabaseDialContext(
				context.Background(),
				"tcp",
				address,
			)

			if conn != nil {
				conn.Close()
				t.Fatal("expected no connection")
			}

			if !errors.Is(err, errs.ErrBlockedAddress) {
				t.Fatalf(
					"expected ErrBlockedAddress, got %v",
					err,
				)
			}
		})
	}
}

func TestSafeDatabaseDialContextRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := safeDatabaseDialContext(
		ctx,
		"tcp",
		"8.8.8.8:5432",
	)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

type fakeDatabaseResolver struct {
	addresses []net.IPAddr
	err       error
}

func (f fakeDatabaseResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f.addresses, f.err
}

func TestSafeDatabaseDialContextRejectsMixedDNSResults(t *testing.T) {
	resolver := fakeDatabaseResolver{
		addresses: []net.IPAddr{
			{IP: net.ParseIP("8.8.8.8")},
			{IP: net.ParseIP("192.168.1.10")},
		},
	}

	conn, err := safeDatabaseDialContextWithResolver(context.Background(), "tcp", "db.example.test:5432", resolver)

	if conn != nil {
		conn.Close()
		t.Fatal("expected no connection")
	}

	if !errors.Is(err, errs.ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress, got %v", err)
	}
}

func TestSafeDatabaseDialContextRejectsEmptyDNSResults(t *testing.T) {
	resolver := fakeDatabaseResolver{}

	_, err := safeDatabaseDialContextWithResolver(context.Background(), "tcp", "db.example.test:5432", resolver)

	if err == nil {
		t.Fatal("expected error for empty DNS results")
	}
}
