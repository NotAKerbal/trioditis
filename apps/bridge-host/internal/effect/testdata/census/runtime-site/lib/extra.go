package lib

import (
	"context"

	"census.invalid/fx/effect"
)

// Dyn passes a site built at run time.
func (c *Client) Dyn(ctx context.Context, name string) error {
	s := effect.Declare(name, effect.ClassAct)
	return c.write(ctx, s, nil)
}
