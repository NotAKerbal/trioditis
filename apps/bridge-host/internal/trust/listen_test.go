package trust

import (
	"errors"
	"net"
	"strings"
	"testing"
)

func TestListenAddrs(t *testing.T) {
	names := map[string][]net.IP{
		"messages-bind":      {net.ParseIP("10.216.120.5")},
		"bridge-trust-hosts": {net.ParseIP("10.216.122.5")},
		"both-networks":      {net.ParseIP("10.216.120.5"), net.ParseIP("10.216.122.5")},
		"bind-again":         {net.ParseIP("10.216.120.5")},
		"bind-twin":          {net.ParseIP("10.216.120.6")},
		"localhost":          {net.ParseIP("127.0.0.1")},
	}
	resolve := func(host string) ([]net.IP, error) {
		if ip := net.ParseIP(host); ip != nil {
			return []net.IP{ip}, nil
		}
		if ips, ok := names[host]; ok {
			return ips, nil
		}
		return nil, errors.New("no such host")
	}
	ifaces := map[string]string{"10.216.120.5": "eth0", "10.216.120.6": "eth0", "10.216.122.5": "eth1", "127.0.0.1": "lo"}
	ifaceOf := func(ip net.IP) (string, error) {
		if name, ok := ifaces[ip.String()]; ok {
			return name, nil
		}
		return "", errors.New("not here")
	}

	bind, hosts, err := ListenAddrs("messages-bind:8620", "bridge-trust-hosts:8621", resolve, ifaceOf)
	if err != nil || bind != "10.216.120.5:8620" || hosts != "10.216.122.5:8621" {
		t.Fatalf("the stack's settings: %q %q %v", bind, hosts, err)
	}

	for name, c := range map[string][2]string{
		"a bare port":            {":8620", "bridge-trust-hosts:8621"},
		"IPv4 wildcard":          {"0.0.0.0:8620", "bridge-trust-hosts:8621"},
		"IPv6 wildcard":          {"[::]:8620", "bridge-trust-hosts:8621"},
		"hosts wildcard":         {"messages-bind:8620", "0.0.0.0:8621"},
		"loopback":               {"localhost:8620", "bridge-trust-hosts:8621"},
		"a name on two networks": {"both-networks:8620", "bridge-trust-hosts:8621"},
		"one address twice":      {"messages-bind:8620", "bind-again:8621"},
		"one interface twice":    {"messages-bind:8620", "bind-twin:8621"},
		"not this machine's":     {"10.9.9.9:8620", "bridge-trust-hosts:8621"},
		"unresolvable":           {"nowhere:8620", "bridge-trust-hosts:8621"},
		"no port":                {"messages-bind", "bridge-trust-hosts:8621"},
		"port 0":                 {"messages-bind:0", "bridge-trust-hosts:8621"},
		"multicast":              {"224.0.0.1:8620", "bridge-trust-hosts:8621"},
	} {
		if b, h, err := ListenAddrs(c[0], c[1], resolve, ifaceOf); err == nil {
			t.Errorf("%s: accepted as %q %q", name, b, h)
		} else if !strings.Contains(err.Error(), "TRUST_") {
			t.Errorf("%s: the refusal doesn't name the setting: %v", name, err)
		}
	}
}
