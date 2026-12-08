// Package helper is an imported connector helper that writes to the provider's connection
// with no gate: the census must find it though no target names it.
package helper

import "net"

// Frame writes a frame.
func Frame(conn net.Conn, b []byte) error {
	_, err := conn.Write(b)
	return err
}
