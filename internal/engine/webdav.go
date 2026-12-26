package engine

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ACnoway/duobei/internal/outbound"
)

var davDNSLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Canonicalize only equivalent bases. DNS and IP policy are enforced on
// every actual connection, not by a one-time lookup when saving a credential.
func parseDAVEndpoint(raw string) *url.URL {
	if len(raw) > 2048 || strings.ContainsAny(raw, " ?#\\") {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return nil
		}
		host = "[" + ip.String() + "]"
	} else {
		if len(host) > 253 {
			return nil
		}
		for label := range strings.SplitSeq(host, ".") {
			if !davDNSLabel.MatchString(label) {
				return nil
			}
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil
		}
		if n != 443 {
			host += ":" + strconv.Itoa(int(n))
		}
	}
	if u.Path != "" && !validDAVPath(u) {
		return nil
	}
	return &url.URL{Scheme: "https", Host: host, Path: strings.TrimSuffix(u.Path, "/") + "/"}
}

func validDAVPath(u *url.URL) bool {
	// Reject rather than clean traversal, encoded separators, double encoding
	// and other ambiguous forms that a DAV server could normalize differently.
	p := u.Path
	return strings.HasPrefix(p, "/") && p != "//" && (p == "/" || path.Clean(p) == strings.TrimSuffix(p, "/")) &&
		utf8.ValidString(p) && strings.IndexFunc(p, unicode.IsControl) == -1 &&
		!strings.ContainsAny(p, "%\\?#;") && !strings.Contains(strings.ToLower(u.EscapedPath()), "%2f")
}

// A per-command capability header (Rclone's WebDAV headers option) lets us
// keep the upstream path unchanged. Rclone's DAV listing code uses the path
// of each href, not its authority, and builds subsequent requests against
// the configured base. No buffering or rewriting of untrusted XML is needed.
const davCapability = "X-Duobei-Webdav"

type davBridge struct {
	base               *url.URL
	local, token, root string
	transport          *http.Transport
}

func newDAVBridge(base *url.URL, folder, local string) *davBridge {
	return &davBridge{
		base: base, local: local, root: base.Path + folder, token: rand.Text(),
		transport: &http.Transport{
			DialContext:            outbound.DialContext, // No proxy; TLS verifies base.Host.
			TLSHandshakeTimeout:    8 * time.Second,
			ResponseHeaderTimeout:  60 * time.Second,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			DisableCompression:     true,
		},
	}
}

func startDAVBridge(ctx context.Context, base *url.URL, folder string) (local, token string, err error) {
	if ctx.Done() == nil || ctx.Err() != nil || base == nil {
		return "", "", ErrCloudProbe
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", ErrCloudProbe
	}
	bridge := newDAVBridge(base, folder, ln.Addr().String())
	server := &http.Server{
		Handler:           bridge,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	context.AfterFunc(ctx, func() {
		_ = server.Close()
		bridge.transport.CloseIdleConnections()
	})
	go server.Serve(ln)
	return "http://" + bridge.local + base.EscapedPath(), bridge.token, nil
}

func (b *davBridge) inRoot(u *url.URL) bool {
	return validDAVPath(u) && (u.Path == b.root || strings.HasPrefix(u.Path, b.root+"/"))
}

func (b *davBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != b.local || r.Header.Get(davCapability) != b.token || r.URL.IsAbs() || r.URL.RawQuery != "" || r.URL.ForceQuery {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// `rclone about` asks only for quota at the base URL.
	quota := r.Method == "PROPFIND" && r.Header.Get("Depth") == "0" && r.URL.Path == b.base.Path
	if !quota && !b.inRoot(r.URL) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// Never resolve a request, href or Destination as an outbound URL.
	// Only a checked path can be combined with the fixed HTTPS authority.
	out := r.Clone(r.Context())
	out.RequestURI, out.Host = "", b.base.Host
	out.URL = &url.URL{Scheme: "https", Host: b.base.Host, Path: r.URL.Path}
	out.Header = make(http.Header)
	for _, key := range []string{"Authorization", "Content-Type", "Depth", "If-Match", "If-None-Match", "Overwrite", "Range", "User-Agent"} {
		if v := r.Header.Get(key); v != "" {
			out.Header.Set(key, v)
		}
	}
	switch r.Method {
	case "PROPFIND", "MKCOL", "GET", "HEAD", "PUT", "DELETE", "PROPPATCH", "OPTIONS":
	case "MOVE", "COPY":
		dst, err := url.Parse(r.Header.Get("Destination"))
		if err != nil || dst.Scheme != "http" || dst.Host != b.local || dst.User != nil || dst.RawQuery != "" || dst.Fragment != "" || !b.inRoot(dst) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		dst.Scheme, dst.Host = "https", b.base.Host
		out.Header.Set("Destination", dst.String())
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	// RoundTrip cannot follow redirects. Never pass a redirect, Location,
	// server error details or arbitrary headers back to the external tool.
	resp, err := b.transport.RoundTrip(out)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || (resp.StatusCode >= 300 && resp.StatusCode < 400) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if resp.StatusCode >= 400 {
		w.WriteHeader(resp.StatusCode)
		return
	}
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag", "DAV"} {
		if v := resp.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler) // Never turn a truncated backup read into success.
	}
}
