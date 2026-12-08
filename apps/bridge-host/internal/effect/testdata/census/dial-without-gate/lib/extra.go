package lib

import "net"

// Raw dials with no gate.
func Raw(addr string) (net.Conn, error) { return net.Dial("tcp", addr) }
