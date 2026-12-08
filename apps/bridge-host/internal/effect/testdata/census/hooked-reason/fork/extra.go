package fork

import "net"

// Raw writes without the hook, listed with a reason.
func Raw(conn net.Conn) error {
	_, err := conn.Write(nil)
	return err
}
