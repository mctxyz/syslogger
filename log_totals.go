package syslogger

import (
	"maps"
	"sync"
	"time"

	"github.com/mctxyz/syslogger/internal/catalog"
	"github.com/mctxyz/syslogger/internal/diagnostic"
	"github.com/mctxyz/syslogger/internal/logging"
)

const logTotalsSaveInterval = 10 * time.Second

// logTotalsState 管理所属实例的累计保存；published 是只读的已保存快照。
// 保存锁与快照锁分开，指标读取不等待磁盘写入。
type logTotalsState struct {
	saveMu    sync.Mutex
	store     catalog.Store
	mu        sync.RWMutex
	published map[string]logging.Totals
	reporter  diagnostic.Reporter
	stop      chan struct{}
	done      chan struct{}
}

func (m *Manager) startLogTotals() {
	state := &m.logTotals
	state.stop = make(chan struct{})
	state.done = make(chan struct{})
	state.saveMu.Lock()
	err := m.loadLogTotals()
	state.saveMu.Unlock()
	if err != nil {
		m.reportLogTotals(err)
	}
	go m.runLogTotals()
}

func (m *Manager) runLogTotals() {
	defer close(m.logTotals.done)
	defer m.publishLogTotals()
	ticker := time.NewTicker(logTotalsSaveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.publishLogTotals()
		case <-m.logTotals.stop:
			return
		}
	}
}

// loadLogTotals 在保存锁内恢复可信基线；空 map 表示有效的零基线。
func (m *Manager) loadLogTotals() error {
	totals, err := m.logTotals.store.LoadLogTotals(m.id.Project, m.id.InstanceID)
	if err != nil {
		return err
	}
	m.logTotals.mu.Lock()
	m.logTotals.published = totals
	m.logTotals.mu.Unlock()
	return nil
}

func (m *Manager) savedLogTotals() map[string]logging.Totals {
	m.logTotals.mu.RLock()
	defer m.logTotals.mu.RUnlock()
	return m.logTotals.published
}

// publishLogTotals 保存完整累计后发布快照，失败时将本批增量合回队列。
func (m *Manager) publishLogTotals() {
	state := &m.logTotals
	state.saveMu.Lock()
	defer state.saveMu.Unlock()
	saved := m.savedLogTotals()
	if saved == nil {
		if err := m.loadLogTotals(); err != nil {
			m.reportLogTotals(err)
			return
		}
		saved = m.savedLogTotals()
	}
	if err := state.store.CheckRoot(); err != nil {
		m.reportLogTotals(err)
		return
	}
	type batch struct {
		queue  *logging.Queue
		totals logging.Totals
	}
	var batches []batch
	updated := maps.Clone(saved)
	collect := func(queue *logging.Queue, name string) {
		delta := queue.TakeTotals()
		if delta == (logging.Totals{}) {
			return
		}
		totals := updated[name]
		totals.Add(delta)
		updated[name] = totals
		batches = append(batches, batch{queue: queue, totals: delta})
	}
	m.mu.RLock()
	if m.startupLogs != nil {
		collect(m.startupLogs, diagnostic.ComponentName)
	}
	for _, component := range m.components {
		collect(component.logs, component.name)
	}
	m.mu.RUnlock()
	if len(batches) == 0 {
		return
	}
	if err := state.store.SaveLogTotals(m.id.Project, m.id.InstanceID, updated); err != nil {
		for _, batch := range batches {
			batch.queue.RestoreTotals(batch.totals)
		}
		m.reportLogTotals(err)
		return
	}
	state.mu.Lock()
	state.published = updated
	state.mu.Unlock()
}

func (m *Manager) reportLogTotals(err error) {
	m.logTotals.reporter.Printf(
		"project=%q instance_id=%q: 保存或恢复日志累计失败: %v",
		m.id.Project,
		m.id.InstanceID,
		err,
	)
}
