package client

import (
	"net"
	"testing"
	"time"
)

// onTailnet makes this computer look on the tailnet (true) or off it for
// plainOK, whatever the machine running the tests is.
func onTailnet(t *testing.T, on bool) {
	t.Helper()
	old := localAddrs
	t.Cleanup(func() { localAddrs = old })
	localAddrs = func() ([]net.Addr, error) {
		addrs := []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.1.20"), Mask: net.CIDRMask(24, 32)}}
		if on {
			addrs = append(addrs,
				&net.IPNet{IP: net.ParseIP("100.64.0.7"), Mask: net.CIDRMask(32, 32)},
				&net.IPNet{IP: net.ParseIP("fd7a:115c:a1e0::7"), Mask: net.CIDRMask(128, 128)})
		}
		return addrs, nil
	}
}

func TestPlainHTTPToATailnetAddressNeedsTailscaleUp(t *testing.T) {
	onTailnet(t, false)
	for _, addr := range []string{"100.64.0.1:7420", "[fd7a:115c:a1e0::1]:7420", "[::ffff:100.64.0.1]:7420"} {
		if plainOK(addr) {
			t.Errorf("plainOK(%q) with Tailscale down: the request would leave in the clear", addr)
		}
	}
	if !plainOK("127.0.0.1:7420") || !plainOK("[::1]:7420") {
		t.Error("loopback does not depend on Tailscale")
	}
}

func TestPlainHTTPGoesToTheTailnetOrLoopbackOnly(t *testing.T) {
	onTailnet(t, true)
	for addr, want := range map[string]bool{
		"100.64.0.1:7420":                                true,
		"100.100.1.2:443":                                true,
		"100.127.255.254:7420":                           true,
		"[fd7a:115c:a1e0::1]:7420":                       true,
		"[fd7a:115c:a1e0:ab12:4843:cd96:6258:b240]:7420": true,
		"[::ffff:100.64.0.1]:7420":                       true,
		"127.0.0.1:7420":                                 true,
		"127.8.9.10:7420":                                true,
		"[::1]:7420":                                     true,
		"192.0.2.1:7420":                                 false,
		"100.63.255.255:7420":                            false,
		"100.128.0.0:7420":                               false,
		"10.0.0.1:7420":                                  false,
		"192.168.1.5:7420":                               false,
		"0.0.0.0:7420":                                   false,
		"8.8.8.8:80":                                     false,
		"[fd7a:115c:a1e1::1]:7420":                       false,
		"[2001:db8::1]:7420":                             false,
		"[fe80::1%eth0]:7420":                            false,
		"not-an-address":                                 false,
	} {
		if got := plainOK(addr); got != want {
			t.Errorf("plainOK(%q) = %v, want %v", addr, got, want)
		}
	}
	// https is checked by the node's certificate instead, wherever it is
	for raw, restricted := range map[string]bool{"http://node:7420": true, "https://node.example.ts.net:7420": false, "https://example.com": false} {
		u, err := ParseNodeURL(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := tailnetDialer(u, time.Second).Control != nil; got != restricted {
			t.Errorf("%s: address rule %v, want %v", raw, got, restricted)
		}
	}
}
