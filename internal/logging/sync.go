package logging

import (
	"context"
	"fmt"

	"github.com/mctxyz/syslogger/internal/journalwire"
)

// SendSync 使用本次调用独占的连接交付事件，接收截止、活动及失败计数与普通队列共用。
func (q *Queue) SendSync(ctx context.Context, entry *Entry) error {
	q.mu.Lock()
	if q.closing {
		q.mu.Unlock()
		q.Reject()
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		q.Reject()
		return err
	}
	// 接收截止后不再 Add；协调任务在四组退出后等待这些调用完成。
	q.syncSending.Add(1)
	q.pending.Add(1)
	q.totals.increment(entry.Severity)
	q.recordActivity()
	q.mu.Unlock()
	defer q.syncSending.Done()

	sendCtx, cancel := context.WithCancel(ctx)
	stopQueueCancel := context.AfterFunc(q.ctx, cancel)
	defer stopQueueCancel()
	defer cancel()
	group := journalwire.GroupForSeverity(uint8(entry.Severity))
	// 仅复用构造时固定的组配置，同步连接的生命周期属于本次调用。
	source := &q.groups[group].transport
	tr := transport{
		group:     group,
		path:      source.path,
		id:        source.id,
		component: source.component,
	}
	// 取消通过关闭本次独立连接唤醒写入，数据报及 memfd 路径共享同一取消边界。
	stopWrite := context.AfterFunc(sendCtx, tr.close)
	defer stopWrite()
	defer tr.close()
	_, err := tr.send(sendCtx, entry, nil)
	if err != nil && sendCtx.Err() != nil {
		err = sendCtx.Err()
	}
	q.mu.Lock()
	if err != nil {
		q.failed.Add(1)
		if q.closing {
			q.closeFailures++
		}
	}
	q.pending.Add(-1)
	q.mu.Unlock()
	if err != nil {
		return fmt.Errorf("syslogger: %s: 同步发送失败: %w", q.identity, err)
	}
	return nil
}
