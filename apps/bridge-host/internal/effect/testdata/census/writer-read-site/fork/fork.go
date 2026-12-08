package fork

import (
	"context"
	"net"
)

var siteFrame = DeclareEffectSite("fx/fork-frame", EffectRead)

// Ping writes a keep-alive through the hook.
func Ping(ctx context.Context, conn net.Conn) error {
	if _, err := effectCheck(ctx, siteFrame); err != nil {
		return err
	}
	_, err := conn.Write([]byte("ping"))
	return err
}
