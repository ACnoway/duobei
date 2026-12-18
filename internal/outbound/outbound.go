// Package outbound limits connections to operator-approved destinations.
package outbound

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	allowEnv    = "DUOBEI_OUTBOUND_ALLOW_CIDRS"
	dialTimeout = 8 * time.Second
	maxTimeout  = 30 * time.Second
)

var (
	ErrDenied   = errors.New("outbound destination denied")
	ErrRedirect = errors.New("outbound redirects are disabled")
	private     = prefixes("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8", "fc00::/7", "::1/128")
	globalIPv6  = netip.MustParsePrefix("2000::/3")
	// IsGlobalUnicast alone also accepts special-purpose and reserved addresses.
	reserved = prefixes(
		"0.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "192.0.0.0/24", "192.0.2.0/24",
		"192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24", "192.175.48.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "2620:4f:8000::/48", "3fff::/20",
		// Azure platform services and EC2's IPv6 metadata, time and DNS endpoints.
		"168.63.129.16/32", "fd00:ec2::/64",
	)
)

func prefixes(values ...string) []netip.Prefix {
	result := make([]netip.Prefix, 0, len(values))
	for _, s := range values {
		result = append(result, netip.MustParsePrefix(s))
	}
	return result
}

func allowed(ip netip.Addr, config string) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	for _, block := range private {
		if !block.Contains(ip) {
			continue
		}
		// A broad or malformed CIDR must not accidentally open private access.
		for raw := range strings.SplitSeq(config, ",") {
			p, err := netip.ParsePrefix(strings.TrimSpace(raw))
			if err == nil && p.Bits() >= block.Bits() && p == p.Masked() && p.Contains(ip) {
				return true
			}
		}
		return false
	}
	return ip.IsGlobalUnicast() && (ip.Is4() || globalIPv6.Contains(ip))
}

// DialContext checks the entire DNS answer and dials only those numeric addresses,
// never asking a second resolver to reinterpret an approved hostname. Callers of
// raw TCP must additionally set a deadline on their protocol exchange.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return dial(ctx, network, addr, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
}

func dial(ctx context.Context, network, addr string,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	connect func(context.Context, string, string) (net.Conn, error),
) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, ErrDenied
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || strings.ContainsAny(host, "@%/\\") {
		return nil, ErrDenied
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return nil, ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	ips, err := lookup(ctx, "ip"+strings.TrimPrefix(network, "tcp"), host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, ErrDenied
	}
	config := os.Getenv(allowEnv)
	for _, ip := range ips {
		if !allowed(ip, config) {
			return nil, ErrDenied
		}
	}
	for _, ip := range ips {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var conn net.Conn
		conn, err = connect(ctx, network, netip.AddrPortFrom(ip.Unmap(), uint16(n)).String())
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}

type transport struct{ base *http.Transport }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Opaque != "" || u.Hostname() == "" || (req.Host != "" && req.Host != u.Host) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, ErrDenied
	}
	resp, err := t.base.RoundTrip(req)
	// Reject even a redirect without a Location or a replayable request body.
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, ErrRedirect
	}
	return resp, err
}

// Client uses no environment proxy and checks each new connection. The URL is
// left intact so HTTPS still verifies the original hostname, not the pinned IP.
func Client(timeout time.Duration) *http.Client {
	if timeout <= 0 || timeout > maxTimeout {
		timeout = maxTimeout
	}
	return &http.Client{
		Timeout: timeout,
		Transport: transport{base: &http.Transport{
			DialContext:            DialContext,
			DisableKeepAlives:      true,
			TLSHandshakeTimeout:    dialTimeout,
			ResponseHeaderTimeout:  timeout,
			MaxResponseHeaderBytes: 64 << 10,
		}},
	}
}
