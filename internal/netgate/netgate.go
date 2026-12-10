// Package netgate keeps slackcli from calling Slack while the corporate VPN
// is down.
//
// Slack's security checks sign the whole session out (desktop app and
// phone included) when its "d" cookie shows up from a new address in a
// client that is not the Slack app. Every such sign-out seen so far
// happened while the GlobalProtect tunnel was down: right after the Mac
// woke up before the VPN came back, while GlobalProtect switched gateway,
// and while it failed to build a tunnel over iPhone tethering. Refusing to
// send anything during those windows keeps the cookie on the VPN's
// addresses.
//
// The check is local and cheap: on macOS the tunnel is up when a utun
// interface has an IPv4 address that is not link-local (GlobalProtect gives
// the tunnel one from the corporate range; the system's other utun
// interfaces only have IPv6 link-local addresses).
//
// By default the check only applies on a Mac where GlobalProtect is
// installed: a personal Mac with no VPN keeps working. SLACKCLI_REQUIRE_VPN
// set to 1, true, yes or on applies it anyway; 0, false, no or off turns it
// off. It never applies outside macOS.
package netgate

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/maelvls/slackcli/internal/appinfo"
)

// AuditCode is the error recorded in the audit log for a request that was
// not sent because the VPN was down.
const AuditCode = "vpn_down"

// EnvSuffix names the variable that turns the check off
// (SLACKCLI_REQUIRE_VPN=0).
const EnvSuffix = "REQUIRE_VPN"

// DownError is returned instead of sending a request while the VPN is
// down. It is a net.Error, so that the commands that wait (message wait,
// inbox wait, watch) treat it as a network outage and try again later
// rather than give up.
type DownError struct{ Host string }

func (e *DownError) Error() string {
	return "not calling " + e.Host + ": the VPN (GlobalProtect) is down, and Slack signs the session out " +
		"(desktop app and phone too) when its cookie is used from another address; connect the VPN, " +
		"or set " + appinfo.EnvName(EnvSuffix) + "=0 to call Slack anyway"
}

func (e *DownError) Timeout() bool   { return false }
func (e *DownError) Temporary() bool { return true }

var _ net.Error = (*DownError)(nil)

// IsDown reports whether err is, or wraps, a DownError.
func IsDown(err error) bool {
	var d *DownError
	return errors.As(err, &d)
}

// Probe reports whether the VPN tunnel is up. It is a variable for tests.
var Probe = tunnelUp

// vpnInstalled reports whether GlobalProtect is installed, which is what
// makes the check apply by default. It is a variable for tests.
var vpnInstalled = func() bool {
	_, err := os.Stat("/Applications/GlobalProtect.app")
	return err == nil
}

// activeInTests turns the check on inside test binaries, where it is off so
// that the tests of other packages do not depend on the VPN of the machine
// they run on.
var activeInTests = false

// enabled reports whether requests are checked at all.
func enabled() bool {
	if testing.Testing() && !activeInTests {
		return false
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	_, v := appinfo.EnvSource(EnvSuffix)
	switch strings.ToLower(v) {
	case "0", "false", "no", "off":
		return false
	case "1", "true", "yes", "on":
		return true
	}
	return vpnInstalled()
}

// Check returns a DownError when a request to host must not be sent.
// Loopback hosts are never refused.
func Check(host string) error {
	if !enabled() || isLoopback(host) {
		return nil
	}
	if Probe() {
		return nil
	}
	return &DownError{Host: host}
}

func isLoopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && addr.IsLoopback()
}

// tunnelUp reports whether a utun interface that is up has an IPv4 address
// that is not link-local. An error reading the interfaces counts as down.
func tunnelUp() bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, iface := range ifaces {
		if !strings.HasPrefix(iface.Name, "utun") || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if tunnelAddr(a) {
				return true
			}
		}
	}
	return false
}

// tunnelAddr reports whether a is an IPv4 address that a VPN would assign:
// not link-local (169.254/16) and not the 192.0.0.0/29 range CLAT uses on
// an IPv6-only tethered network.
func tunnelAddr(a net.Addr) bool {
	ipnet, ok := a.(*net.IPNet)
	if !ok {
		return false
	}
	ip, ok := netip.AddrFromSlice(ipnet.IP)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	if !ip.Is4() || ip.IsLinkLocalUnicast() || ip.IsLoopback() {
		return false
	}
	return !netip.MustParsePrefix("192.0.0.0/29").Contains(ip)
}

// Transport wraps rt (http.DefaultTransport when nil) so that it refuses
// requests while the VPN is down.
func Transport(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	if _, ok := rt.(*transport); ok {
		return rt
	}
	return &transport{next: rt}
}

type transport struct{ next http.RoundTripper }

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := Check(req.URL.Host); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	return t.next.RoundTrip(req)
}
