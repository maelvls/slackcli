package netgate

import (
	"errors"
	"net"
	"net/http"
	"runtime"
	"testing"
)

// gate turns the check on for one test, with the VPN up or down.
func gate(t *testing.T, up bool) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the VPN is only checked on macOS")
	}
	activeInTests = true
	probe, installed := Probe, vpnInstalled
	Probe = func() bool { return up }
	vpnInstalled = func() bool { return true }
	t.Cleanup(func() { activeInTests, Probe, vpnInstalled = false, probe, installed })
	t.Setenv("SLACKCLI_REQUIRE_VPN", "")
}

// A Mac without GlobalProtect (a personal one) is not checked, unless
// SLACKCLI_REQUIRE_VPN asks for it.
func TestCheckWithoutGlobalProtect(t *testing.T) {
	gate(t, false)
	vpnInstalled = func() bool { return false }
	if err := Check("kubernetes.slack.com"); err != nil {
		t.Errorf("Check without GlobalProtect = %v, want nil", err)
	}
	t.Setenv("SLACKCLI_REQUIRE_VPN", "1")
	if err := Check("kubernetes.slack.com"); !IsDown(err) {
		t.Errorf("Check with SLACKCLI_REQUIRE_VPN=1 = %v, want a DownError", err)
	}
}

func TestCheck(t *testing.T) {
	gate(t, false)
	err := Check("panw-global.slack.com")
	if !IsDown(err) {
		t.Fatalf("Check with the VPN down = %v, want a DownError", err)
	}
	var ne net.Error
	if !errors.As(err, &ne) {
		t.Errorf("a DownError must be a net.Error, so that waiting commands try again")
	}
	for _, host := range []string{"127.0.0.1:8080", "localhost", "[::1]:443"} {
		if err := Check(host); err != nil {
			t.Errorf("Check(%q) = %v, want loopback hosts allowed", host, err)
		}
	}

	t.Setenv("SLACKCLI_REQUIRE_VPN", "0")
	if err := Check("panw-global.slack.com"); err != nil {
		t.Errorf("Check with SLACKCLI_REQUIRE_VPN=0 = %v, want nil", err)
	}
}

func TestCheckVPNUp(t *testing.T) {
	gate(t, true)
	if err := Check("panw-global.slack.com"); err != nil {
		t.Errorf("Check with the VPN up = %v", err)
	}
}

func TestCheckOffInOtherTests(t *testing.T) {
	probe := Probe
	Probe = func() bool { return false }
	t.Cleanup(func() { Probe = probe })
	if err := Check("panw-global.slack.com"); err != nil {
		t.Errorf("Check inside a test binary = %v, want nil unless a test turns it on", err)
	}
}

type countingRT struct{ n int }

func (c *countingRT) RoundTrip(*http.Request) (*http.Response, error) {
	c.n++
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

func TestTransport(t *testing.T) {
	gate(t, false)
	next := &countingRT{}
	rt := Transport(next)
	if Transport(rt) != rt {
		t.Error("wrapping twice must not stack the check")
	}
	req, _ := http.NewRequest("POST", "https://panw-global.slack.com/api/auth.test", http.NoBody)
	if _, err := rt.RoundTrip(req); !IsDown(err) {
		t.Errorf("RoundTrip with the VPN down = %v, want a DownError", err)
	}
	if next.n != 0 {
		t.Errorf("%d requests sent with the VPN down, want 0", next.n)
	}

	Probe = func() bool { return true }
	if _, err := rt.RoundTrip(req); err != nil || next.n != 1 {
		t.Errorf("RoundTrip with the VPN up: err %v, %d requests sent", err, next.n)
	}
}

func TestTunnelAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"10.47.230.115/32": true,  // a GlobalProtect address
		"169.254.12.1/16":  false, // link-local
		"192.0.0.2/29":     false, // CLAT on an IPv6-only tethered network
		"fe80::1/64":       false,
		"2a01:e0a::1/64":   false,
		"100.64.1.2/10":    true,
		"127.0.0.1/8":      false,
		"192.168.1.66/24":  true,
		"192.0.0.9/32":     true,
	} {
		ip, ipnet, err := net.ParseCIDR(addr)
		if err != nil {
			t.Fatal(err)
		}
		ipnet.IP = ip
		if got := tunnelAddr(ipnet); got != want {
			t.Errorf("tunnelAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestTunnelUpOnThisMachine(t *testing.T) {
	// Not an assertion: the machine may or may not be on the VPN. It
	// checks that reading the interfaces works.
	t.Logf("tunnel up: %v", tunnelUp())
}
