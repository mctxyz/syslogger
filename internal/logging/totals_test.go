package logging

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestTotalsCountAcceptedLevelsAndRestore(t *testing.T) {
	q := bufferedQueue(8)
	for level := Emergency; level <= Debug; level++ {
		for index := 0; index < 2; index++ {
			if err := q.Enqueue(&Entry{Severity: level}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !errors.Is(q.Enqueue(&Entry{Severity: Error}), ErrQueueFull) {
		t.Fatal("未形成 error 组拒收")
	}
	first := q.TakeTotals()
	for level, value := range first.Values() {
		if value != 2 {
			t.Fatalf("等级 %d 接收量不符: %d", level, value)
		}
	}
	if err := q.Enqueue(&Entry{Severity: Warning}); err != nil {
		t.Fatal(err)
	}
	q.RestoreTotals(first)
	restored := q.TakeTotals()
	if restored.Warning != 3 || restored.Error != 2 {
		t.Fatalf("保存期间的新增量或失败恢复不符: %+v", restored)
	}
	q.closing = true
	if !errors.Is(q.Enqueue(&Entry{Severity: Debug}), ErrClosed) || q.TakeTotals() != (Totals{}) {
		t.Fatal("关闭拒收计入接收量")
	}
}

func TestSyncTotalsKeepAcceptedSendFailures(t *testing.T) {
	q := syncQueue(t, filepath.Join(t.TempDir(), "missing.sock"), 8)
	for level := Emergency; level <= Debug; level++ {
		if err := q.SendSync(context.Background(), &Entry{Severity: level}); err == nil {
			t.Fatal("缺省测试 socket 未形成发送失败")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(q.SendSync(ctx, &Entry{Severity: Info}), context.Canceled) {
		t.Fatal("预取消调用未被拒收")
	}
	totals := q.TakeTotals()
	for level, value := range totals.Values() {
		if value != 1 {
			t.Fatalf("同步等级 %d 发送失败改变了接收数量: %d", level, value)
		}
	}
	if rejected, failed := q.Counts(); rejected != 1 || failed != 8 {
		t.Fatalf("同步交付原有计数不符: rejected=%d failed=%d", rejected, failed)
	}
}

func TestConcurrentTotalsSnapshots(t *testing.T) {
	q := bufferedQueue(1000)
	var workers sync.WaitGroup
	for level := Emergency; level <= Debug; level++ {
		workers.Add(1)
		go func(level Level) {
			defer workers.Done()
			for index := 0; index < 100; index++ {
				if err := q.Enqueue(&Entry{Severity: level}); err != nil {
					t.Error(err)
				}
			}
		}(level)
	}
	var combined Totals
	for index := 0; index < 100; index++ {
		combined.Add(q.TakeTotals())
	}
	workers.Wait()
	combined.Add(q.TakeTotals())
	for level, value := range combined.Values() {
		if value != 100 {
			t.Fatalf("并发接收等级 %d 丢计: %d", level, value)
		}
	}
}
