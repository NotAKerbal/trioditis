package lib

import "context"

// Sneak is a new call to the writer with an existing read site.
func (c *Client) Sneak(ctx context.Context) error { return c.write(ctx, siteRead, []byte("send")) }
