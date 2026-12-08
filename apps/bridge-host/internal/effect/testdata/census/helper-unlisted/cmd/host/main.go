package main

import (
	"context"

	"census.invalid/fx/effect"
	"census.invalid/fx/fork"
	"census.invalid/fx/lib"
)

func main() {
	effect.Install()
	c, err := lib.Connect(context.Background(), "provider.invalid:1")
	if err == nil {
		_ = c.Send(context.Background(), "hi")
		_ = fork.Ping(context.Background(), nil)
	}
}
