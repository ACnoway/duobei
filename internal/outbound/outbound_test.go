package outbound

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAddressPolicy(t *testing.T) {
	for _, addr := range []string{
		"0.0.0.0", "0.1.2.3", "100.100.100.200", "169.254.169.254", "168.63.129.16",
		"192.0.2.10", "198.18.0.1", "198.51.100.88", "203.0.113.9", "224.0.0.1", "240.0.0.1",
		"::", "fe80::1", "ff02::1", "fd00:ec2::254", "::ffff:169.254.169.254", "64:ff9b::1",
		"2001:db8::1", "2002:7f00:1::1", "3fff::1", "2606:4700::1%zone",
	} {
		ip := netip.MustParseAddr(addr)
		explicit := netip.PrefixFrom(ip, ip.BitLen()).String()
		if allowed(ip, explicit+",fc00::/7,0.0.0.0/0,::/0") {
			t.Errorf("non-overridable address permitted: %s", addr)
		}
	}
	for _, tc := range []struct{ addr, cidr string }{
		{"127.0.0.1", "127.0.0.1/32"}, {"::ffff:127.0.0.1", "127.0.0.1/32"},
		{"::1", "::1/128"}, {"10.20.0.99", "10.20.0.0/16"},
		{"192.168.3.22", "192.168.3.0/24"}, {"172.16.0.1", "172.16.0.0/12"}, {"fd20::a", "fd20::/64"},
	} {
		ip := netip.MustParseAddr(tc.addr)
		if allowed(ip, "") || allowed(ip, "0.0.0.0/0,::/0,127.0.0.1/8,garbage") || !allowed(ip, "10.1.2.3/32, "+tc.cidr) {
			t.Errorf("unexpected exception handling: %+v", tc)
		}
	}
	for _, addr := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !allowed(netip.MustParseAddr(addr), "") {
			t.Errorf("public address denied: %s", addr)
		}
	}
}

func TestDialValidatesAndPinsAllAnswers(t *testing.T) {
	t.Setenv(allowEnv, "")
	public := netip.MustParseAddr("1.1.1.1")
	local := netip.MustParseAddr("127.0.0.1")
	for _, ips := range [][]netip.Addr{nil, {public, local}, {local, public}, {public}} {
		lookups, calls := 0, 0
		lookup := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			lookups++
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > dialTimeout || network != "ip" || host != "notify.example" {
				t.Fatalf("unexpected lookup %q %q, deadline %v", network, host, deadline)
			}
			return ips, nil
		}
		connect := func(ctx context.Context, network, addr string) (net.Conn, error) {
			calls++
			if addr != "1.1.1.1:443" || network != "tcp" {
				t.Fatalf("not dialing a pinned address: %q %q", network, addr)
			}
			return nil, net.ErrClosed
		}
		_, err := dial(t.Context(), "tcp", "notify.example:443", lookup, connect)
		if lookups != 1 {
			t.Fatalf("lookup count: %d", lookups)
		}
		if len(ips) == 1 {
			if calls != 1 || !errors.Is(err, net.ErrClosed) {
				t.Fatalf("public answer: %d calls, %v", calls, err)
			}
		} else if calls != 0 || !errors.Is(err, ErrDenied) {
			t.Fatalf("invalid or mixed answer: %d calls, %v", calls, err)
		}
	}
}

func TestClientProtectsRequestAndRedirect(t *testing.T) {
	t.Setenv(allowEnv, "")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := Client(time.Second)
	if client.Timeout != time.Second || Client(0).Timeout != maxTimeout || Client(time.Hour).Timeout != maxTimeout {
		t.Fatal("timeout not bounded")
	}
	if client.Transport.(transport).base.Proxy != nil {
		t.Fatal("proxy can bypass direct dial")
	}
	if _, err := client.Get(server.URL); !errors.Is(err, ErrDenied) {
		t.Fatalf("loopback not denied: %v", err)
	}
	t.Setenv(allowEnv, "127.0.0.1/32,::1/128")
	for _, target := range []string{strings.Replace(server.URL, "http://", "http://user@", 1), strings.Replace(server.URL, "http://", "ftp://", 1)} {
		if _, err := client.Get(target); !errors.Is(err, ErrDenied) {
			t.Fatalf("unsafe URL not denied: %v", err)
		}
	}
	if _, err := client.Post(server.URL+"/redirect", "text/plain", strings.NewReader("test")); !errors.Is(err, ErrRedirect) {
		t.Fatalf("unexpected redirect result: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("unexpected requests: %d", requests.Load())
	}
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || requests.Load() != 2 {
		t.Fatal("allowed request not delivered")
	}
}
