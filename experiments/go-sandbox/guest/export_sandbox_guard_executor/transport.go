package export_sandbox_guard_executor

// The default HTTP transport of user code. Requests go to wasi:http (and so
// through guard-io's egress filter), except requests for a loopback host
// (127.0.0.0/8, ::1, localhost), which go to Go's in-process wasip1 network,
// where httptest.NewServer and net.Listen listen.
//
// Why this is safe: guard-io refuses loopback anyway (invariant 2), so these
// requests could never succeed through wasi:http. The local path is an
// ordinary net/http Transport whose dialer is Go's wasip1 net package, which
// on wasip1 is a fake, in-memory network (net/net_fake.go): a dial looks up a
// listener of this instance in a map and never calls the host. The guest
// component imports no wasi:sockets, and preview1 has no connect, so there is
// no import through which such a dial could leave the instance. User code
// can already reach the same fake network with &http.Transport{} or
// net.Dial; this only gives http.Get and http.DefaultClient the same view as
// native Go for loopback URLs. As defence in depth, the local transport
// dials loopback addresses only and has no proxy.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"wit_component/wasihttpc"
)

// isLoopbackHost reports whether host (a URL hostname, without brackets or
// port) names a loopback address: localhost, 127.0.0.0/8 or ::1 (also
// IPv4-mapped).
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

var errNotLoopback = errors.New("in-process transport: not a loopback address")

// dialLoopback dials addr on Go's in-process network, after checking that it
// is a loopback address ("localhost" means 127.0.0.1, where httptest
// listens).
func dialLoopback(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errNotLoopback}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
}

// loopbackTransport serves the requests for loopback hosts.
var loopbackTransport = &http.Transport{
	Proxy:                 nil,
	DialContext:           dialLoopback,
	MaxIdleConns:          100,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

// splitTransport sends loopback requests to loopbackTransport and every
// other request to wasi:http.
type splitTransport struct {
	wasi  http.RoundTripper
	local http.RoundTripper
}

func (t *splitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if runEnded {
		return nil, errRunEnded
	}
	if req.URL != nil && isLoopbackHost(req.URL.Hostname()) {
		return t.local.RoundTrip(req)
	}
	return t.wasi.RoundTrip(req)
}

// CloseIdleConnections closes the idle in-process connections
// (http.Client.CloseIdleConnections); wasi:http keeps none.
func (t *splitTransport) CloseIdleConnections() {
	if c, ok := t.local.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

var defaultTransport = &splitTransport{wasi: wasihttpc.DefaultTransport, local: loopbackTransport}
