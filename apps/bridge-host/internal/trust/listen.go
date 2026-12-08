package trust

import (
	"errors"
	"fmt"
	"net"
	"strconv"
)

// ListenAddrs checks the two listener settings and returns the addresses to listen on. The bind
// listener must be reachable only from the network the edge and this service share, and the
// host-read listener only from the one this service and the bridge hosts share, so each
// setting must name exactly one unicast address of this machine, on an interface of its own:
// a wildcard (`:8620`, `0.0.0.0:8620`, `[::]:8620`), a loopback address, a name that resolves to
// several addresses, or both listeners on one interface is refused. The service then listens
// on the addresses resolved here, not on the names, so what was checked is what's bound.
//
// resolve and ifaceOf are net.LookupIP and InterfaceOf outside tests.
func ListenAddrs(bind, hosts string, resolve func(string) ([]net.IP, error), ifaceOf func(net.IP) (string, error)) (string, string, error) {
	bindIP, bindPort, err := listenAddr("TRUST_BIND_ADDR", bind, resolve)
	if err != nil {
		return "", "", err
	}
	hostsIP, hostsPort, err := listenAddr("TRUST_HOSTS_ADDR", hosts, resolve)
	if err != nil {
		return "", "", err
	}
	if bindIP.Equal(hostsIP) {
		return "", "", errors.New("TRUST_BIND_ADDR and TRUST_HOSTS_ADDR are the same address; each must be on its own network")
	}
	bindIface, err := ifaceOf(bindIP)
	if err != nil {
		return "", "", fmt.Errorf("TRUST_BIND_ADDR: %w", err)
	}
	hostsIface, err := ifaceOf(hostsIP)
	if err != nil {
		return "", "", fmt.Errorf("TRUST_HOSTS_ADDR: %w", err)
	}
	if bindIface == hostsIface {
		return "", "", fmt.Errorf("TRUST_BIND_ADDR and TRUST_HOSTS_ADDR are both on %s; each must be on its own network", bindIface)
	}
	return net.JoinHostPort(bindIP.String(), bindPort), net.JoinHostPort(hostsIP.String(), hostsPort), nil
}

func listenAddr(name, value string, resolve func(string) ([]net.IP, error)) (net.IP, string, error) {
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return nil, "", fmt.Errorf("%s isn't <address or name>:<port>", name)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, "", fmt.Errorf("%s's port isn't 1 to 65535", name)
	}
	if host == "" {
		return nil, "", fmt.Errorf("%s has no address, so it would listen on every network", name)
	}
	ips, err := resolve(host)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %q doesn't resolve", name, host)
	}
	var ip net.IP
	for _, candidate := range ips {
		if ip != nil && !ip.Equal(candidate) {
			return nil, "", fmt.Errorf("%s: %q resolves to more than one address", name, host)
		}
		ip = candidate
	}
	if ip == nil {
		return nil, "", fmt.Errorf("%s: %q doesn't resolve", name, host)
	}
	// IsGlobalUnicast excludes the unspecified (wildcard), loopback, link-local, multicast and
	// broadcast addresses, and includes the private ranges Docker networks use.
	if !ip.IsGlobalUnicast() {
		return nil, "", fmt.Errorf("%s: %s isn't one network's unicast address", name, ip)
	}
	return ip, port, nil
}

// InterfaceOf names the interface of this machine that has ip.
func InterfaceOf(ip net.IP) (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.Equal(ip) {
				return iface.Name, nil
			}
		}
	}
	return "", fmt.Errorf("%s isn't an address of this machine", ip)
}
