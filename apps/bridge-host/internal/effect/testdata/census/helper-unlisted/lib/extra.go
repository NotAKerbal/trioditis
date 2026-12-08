package lib

import "census.invalid/fx/helper"

// Push sends through an imported helper.
func (c *Client) Push(b []byte) error { return helper.Frame(c.conn, b) }
