package lib

import "context"

// Task2 is a new call to the entry point above the writer.
func (c *Client) Task2(ctx context.Context) error { return c.ExecuteTasks(ctx, siteTask) }
