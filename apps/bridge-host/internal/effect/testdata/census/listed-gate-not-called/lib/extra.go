package lib

import "net"

// Raw2 is listed with a gate it never calls.
func Raw2(addr string) (net.Conn, error) { return net.Dial("tcp", addr) }
