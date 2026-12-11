package agent

import (
	"context"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 時間校準有效期是十二小時，提前一小時重連並重新交握。
// 只結束同步通道，不碰對話程序，也不放寬指令的期限驗證。
const syncClockRenewAfter = syncproto.HelloClockMaxAge - time.Hour

func (s *syncer) publishWithClockRenewal(ctx context.Context, conn *syncConn) error {
	renewCtx, cancel := context.WithDeadline(ctx, conn.clock.Received.Add(syncClockRenewAfter))
	defer cancel()
	return s.publishLoop(renewCtx, conn)
}
