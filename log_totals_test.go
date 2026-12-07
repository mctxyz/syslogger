package syslogger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/mctxyz/syslogger/internal/catalog"
	"github.com/mctxyz/syslogger/internal/diagnostic"
	"github.com/mctxyz/syslogger/internal/logging"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// totalsManager 在启动后台任务前指定隔离实例文件，验证真实启动恢复流程。
func totalsManager(t *testing.T, cfg Config, root string) *Manager {
	t.Helper()
	normalized, err := cfg.normalized()
	if err != nil {
		t.Fatal(err)
	}
	m := newManager(normalized)
	m.logTotals.store.Root = root
	if m.catalog != nil {
		m.catalog.Root = root
	}
	m.registry.MustRegister(m)
	m.startLogTotals()
	m.startCatalog()
	t.Cleanup(func() {
		_ = m.Close(context.Background())
	})
	return m
}

func assertLogTotal(t *testing.T, m *Manager, component, level string, value float64) {
	t.Helper()
	text, err := m.metricsBytes()
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{
		"project": m.id.Project, "instance_id": m.id.InstanceID,
		"component": component, "level": level,
	}
	if !hasMetricSample(t, string(text), "syslogger_component_logs_total", labels, value) {
		t.Fatalf("累计样本不符: component=%q level=%q want=%v\n%s", component, level, value, text)
	}
}

func TestLogTotalsAllLevelsPersistAndRestore(t *testing.T) {
	captureLogs(t)
	root := preparedCatalogRoot(t)
	cfg := testConfig(t)
	cfg.StateEnabled = false
	m := totalsManager(t, cfg, root)
	c, err := m.Register(ComponentConfig{Name: "rpc"})
	if err != nil {
		t.Fatal(err)
	}
	for level := logging.Emergency; level <= logging.Debug; level++ {
		c.log(level, "异步接收", nil)
		if err := c.logSync(context.Background(), level, "同步接收但发送失败", nil); err == nil {
			t.Fatal("隔离缺省 socket 没有发送失败")
		}
		assertLogTotal(t, m, "rpc", level.String(), 0)
	}
	m.publishLogTotals()
	for level := logging.Emergency; level <= logging.Debug; level++ {
		assertLogTotal(t, m, "rpc", level.String(), 2)
	}
	instances, err := m.logTotals.store.Read()
	if err != nil || len(instances) != 1 || len(instances[0].Components) != 0 {
		t.Fatalf("默认累计意外启用名称目录: %+v %v", instances, err)
	}
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	second := totalsManager(t, cfg, root)
	rpc, err := second.Register(ComponentConfig{Name: "rpc"})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := second.Register(ComponentConfig{Name: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	assertLogTotal(t, second, "rpc", "error", 2)
	assertLogTotal(t, second, "worker", "error", 0)
	rpc.Error("继续累计", nil)
	worker.Warning("独立组件", nil)
	second.publishLogTotals()
	assertLogTotal(t, second, "rpc", "error", 3)
	assertLogTotal(t, second, "worker", "warning", 1)
}

func TestLogTotalsFailureKeepsSnapshotAndPending(t *testing.T) {
	captureLogs(t)
	root := preparedCatalogRoot(t)
	cfg := testConfig(t)
	m := totalsManager(t, cfg, root)
	c := testComponent(t, m, "rpc")
	c.Error("已保存", nil)
	m.publishLogTotals()
	assertLogTotal(t, m, "rpc", "error", 1)
	path := m.logTotals.store.Path(cfg.Project, cfg.InstanceID)
	saved := readSnapshot(t, path)
	if err := os.WriteFile(path, []byte("{broken"), catalog.FileMode); err != nil {
		t.Fatal(err)
	}
	c.Error("保存失败时接收", nil)
	m.publishLogTotals()
	assertLogTotal(t, m, "rpc", "error", 1)
	if got := string(readSnapshot(t, path)); got != "{broken" {
		t.Fatalf("损坏文件被覆盖: %q", got)
	}
	c.Error("恢复前继续接收", nil)
	if err := os.WriteFile(path, saved, catalog.FileMode); err != nil {
		t.Fatal(err)
	}
	m.publishLogTotals()
	assertLogTotal(t, m, "rpc", "error", 3)
	m.publishLogTotals()
	assertLogTotal(t, m, "rpc", "error", 3)
}

func TestLogTotalsUnknownBaselineRecoversWithoutBlockingLogs(t *testing.T) {
	captureLogs(t)
	parent := t.TempDir()
	root := filepath.Join(parent, "not-initialized")
	cfg := testConfig(t)
	cfg.StateEnabled = false
	m := totalsManager(t, cfg, root)
	c, err := m.Register(ComponentConfig{Name: "rpc"})
	if err != nil {
		t.Fatal(err)
	}
	c.Warning("资源尚未初始化", nil)
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "syslogger_component_logs_total" {
			t.Fatal("未知基线被导出为有效累计")
		}
	}
	if err := os.Mkdir(root, catalog.DirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, catalog.DirectoryMode); err != nil {
		t.Fatal(err)
	}
	store := catalog.Store{Root: root}
	if err := store.SaveLogTotals(cfg.Project, cfg.InstanceID, map[string]logging.Totals{"rpc": {Warning: 40}}); err != nil {
		t.Fatal(err)
	}
	m.publishLogTotals()
	assertLogTotal(t, m, "rpc", "warning", 41)
	if err := m.Close(context.Background()); err != nil {
		t.Fatalf("辅助累计故障改变关闭契约: %v", err)
	}
}

func TestLogTotalsCloseSavesBeforeFinalMetricFile(t *testing.T) {
	captureLogs(t)
	cfg := testConfig(t)
	cfg.File.Enabled = true
	cfg.HTTP.Enabled = true
	m := totalsManager(t, cfg, preparedCatalogRoot(t))
	c := testComponent(t, m, "rpc")
	if err := m.StartFile(); err != nil {
		t.Fatal(err)
	}
	c.Info("最终保存", nil)
	handler, err := m.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, handler := range []http.Handler{handler, promhttp.HandlerFor(m.Registry(), promhttp.HandlerOpts{})} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if response.Code != http.StatusOK || !hasMetricSample(t, response.Body.String(), "syslogger_component_logs_total", map[string]string{
			"project": cfg.Project, "instance_id": cfg.InstanceID, "component": "rpc", "level": "info",
		}, 0) {
			t.Fatalf("未保存数量提前导出: %s", response.Body.String())
		}
	}
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{
		"project": cfg.Project, "instance_id": cfg.InstanceID, "component": "rpc", "level": "info",
	}
	if !hasMetricSample(t, string(readSnapshot(t, cfg.File.OutputPath)), "syslogger_component_logs_total", labels, 1) {
		t.Fatal("最终指标文件未包含最终保存数量")
	}
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	totals, err := m.logTotals.store.LoadLogTotals(cfg.Project, cfg.InstanceID)
	if err != nil || totals["rpc"].Info != 1 {
		t.Fatalf("重复关闭重复累计: %v %v", totals, err)
	}
}

func TestLogTotalsConcurrentReceiveSaveAndClose(t *testing.T) {
	captureLogs(t)
	cfg := testConfig(t)
	m := totalsManager(t, cfg, preparedCatalogRoot(t))
	c, err := m.Register(ComponentConfig{Name: "rpc", QueueCapacity: 4096})
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for index := 0; index < 8; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := 0; index < 100; index++ {
				c.Info("并发接收", nil)
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for index := 0; index < 20; index++ {
			m.publishLogTotals()
			_, _ = m.metricsBytes()
		}
	}()
	workers.Wait()
	waitUntil(t, func() bool {
		_, failed := c.logs.Counts()
		return failed == 800
	})
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	totals, err := m.logTotals.store.LoadLogTotals(cfg.Project, cfg.InstanceID)
	if err != nil || totals["rpc"].Info != 800 {
		t.Fatalf("并发保存/关闭丢计或重复: %v %v", totals, err)
	}
}

func TestLogTotalsMetricReadDoesNotWaitForSave(t *testing.T) {
	captureLogs(t)
	cfg := testConfig(t)
	m := totalsManager(t, cfg, preparedCatalogRoot(t))
	c := testComponent(t, m, "rpc")
	c.Error("已保存", nil)
	m.publishLogTotals()
	lock := flock.New(filepath.Join(filepath.Dir(m.logTotals.store.Path(cfg.Project, cfg.InstanceID)), catalog.LockName))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	c.Error("保存等待文件锁", nil)
	saved := make(chan struct{})
	go func() {
		m.publishLogTotals()
		close(saved)
	}()
	waitUntil(t, func() bool {
		if m.logTotals.saveMu.TryLock() {
			m.logTotals.saveMu.Unlock()
			return false
		}
		return true
	})
	collected := make(chan error, 1)
	go func() {
		_, err := m.metricsBytes()
		collected <- err
	}()
	select {
	case err := <-collected:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("指标采集等待了磁盘保存锁")
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	<-saved
	assertLogTotal(t, m, "rpc", "error", 2)
}

func TestLogTotalsPeriodicSave(t *testing.T) {
	captureLogs(t)
	cfg := testConfig(t)
	m := totalsManager(t, cfg, preparedCatalogRoot(t))
	c := testComponent(t, m, "rpc")
	c.Warning("后台周期保存", nil)
	deadline := time.Now().Add(logTotalsSaveInterval + 5*time.Second)
	for m.savedLogTotals()["rpc"].Warning != 1 {
		if time.Now().After(deadline) {
			t.Fatal("后台未在保存周期提交累计")
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertLogTotal(t, m, "rpc", "warning", 1)
}

func TestLogTotalsCrashRecovery(t *testing.T) {
	const rootVariable = "SYSLOGGER_TOTALS_TEST_ROOT"
	if root := os.Getenv(rootVariable); root != "" {
		cfg := Config{Project: "totals", InstanceID: "single", SyslogSocketPath: filepath.Join(root, "missing.sock")}
		m := newManager(cfg.withDefaults())
		m.logTotals.store.Root = root
		m.registry.MustRegister(m)
		m.startLogTotals()
		c, err := m.Register(ComponentConfig{Name: "rpc"})
		if err != nil {
			t.Fatal(err)
		}
		for index := 0; index < 200; index++ {
			c.Error("未保存增量", nil)
		}
		os.Exit(0)
	}
	root := preparedCatalogRoot(t)
	store := catalog.Store{Root: root}
	if err := store.SaveLogTotals("totals", "single", map[string]logging.Totals{"rpc": {Error: 1000}}); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestLogTotalsCrashRecovery$")
	command.Env = append(os.Environ(), rootVariable+"="+root)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("异常退出子进程失败: %s %v", output, err)
	}
	totals, err := store.LoadLogTotals("totals", "single")
	if err != nil || totals["rpc"].Error != 1000 {
		t.Fatalf("未保存增量改变恢复基线: %v %v", totals, err)
	}
	captureLogs(t)
	cfg := testConfig(t)
	cfg.Project = "totals"
	cfg.InstanceID = "single"
	m := totalsManager(t, cfg, root)
	c, err := m.Register(ComponentConfig{Name: "rpc", QueueCapacity: 4096})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 1200; index++ {
		c.Error("重启后增量大于之前采样值", nil)
	}
	m.publishLogTotals()
	assertLogTotal(t, m, "rpc", "error", 2200)
}

func TestSafeNewLogTotalsIncludesStartupDiagnostics(t *testing.T) {
	for _, stateEnabled := range []bool{false, true} {
		t.Run(fmt.Sprint(stateEnabled), func(t *testing.T) {
			captureLogs(t)
			cfg := testConfig(t)
			cfg.StateEnabled = stateEnabled
			cfg.DefaultQueueCapacity = -1
			m := testSafeManager(t, cfg)
			m.publishLogTotals()
			assertLogTotal(t, m, diagnostic.ComponentName, "warning", 1)
			if err := m.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLogTotalsManagerHistoryWithoutStartupDiagnostics(t *testing.T) {
	captureLogs(t)
	root := preparedCatalogRoot(t)
	cfg := testConfig(t)
	store := catalog.Store{Root: root}
	if err := store.SaveLogTotals(cfg.Project, cfg.InstanceID, map[string]logging.Totals{
		diagnostic.ComponentName: {Warning: 7, Error: 2},
	}); err != nil {
		t.Fatal(err)
	}
	for _, stateEnabled := range []bool{false, true} {
		cfg.StateEnabled = stateEnabled
		m := totalsManager(t, cfg, root)
		if m.startupLogs != nil {
			t.Fatal("合法配置产生了初始化纠正队列")
		}
		assertLogTotal(t, m, diagnostic.ComponentName, "warning", 7)
		assertLogTotal(t, m, diagnostic.ComponentName, "error", 2)
		if err := m.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLogTotalsPublicConstructorsSaveOnClose(t *testing.T) {
	for name, constructor := range map[string]func(*testing.T, Config) *Manager{
		"New":     testManager,
		"SafeNew": testSafeManager,
	} {
		t.Run(name, func(t *testing.T) {
			captureLogs(t)
			cfg := testConfig(t)
			m := constructor(t, cfg)
			c := testComponent(t, m, "rpc")
			if err := c.WarningSync(context.Background(), "公共构造器接收", nil); err == nil {
				t.Fatal("缺省测试 socket 未形成发送失败")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := m.Close(ctx); err != nil {
				t.Fatal(err)
			}
			totals, err := m.logTotals.store.LoadLogTotals(cfg.Project, cfg.InstanceID)
			if err != nil || totals["rpc"].Warning != 1 {
				t.Fatalf("公共构造器未接入累计最终保存: %v %v", totals, err)
			}
		})
	}
}

func TestLogTotalsAndCatalogManagerLifecycle(t *testing.T) {
	captureLogs(t)
	root := preparedCatalogRoot(t)
	cfg := testConfig(t)
	cfg.CatalogEnabled = true
	store := catalog.Store{Root: root}
	if err := store.SaveLogTotals(cfg.Project, cfg.InstanceID, map[string]logging.Totals{
		"rpc": {Info: 50},
	}); err != nil {
		t.Fatal(err)
	}
	m := totalsManager(t, cfg, root)
	c := testComponent(t, m, "rpc")
	if err := c.InfoSync(context.Background(), "首次目录活动", nil); err == nil {
		t.Fatal("缺省测试 socket 未形成发送失败")
	}
	waitUntil(t, func() bool {
		instances, err := store.Read()
		return err == nil && len(instances) == 1 && len(instances[0].Components) == 1 &&
			catalogLogCount(instances[0].Components[0]) == 1
	})
	m.publishLogTotals()
	first, err := store.Read()
	if err != nil || len(first) != 1 || len(first[0].Components) != 1 {
		t.Fatalf("共享实例目录不完整: %+v %v", first, err)
	}
	func() {
		// 控制目录同步，单独验证累计保存对原目录字段的保留。
		m.catalogMu.Lock()
		defer m.catalogMu.Unlock()
		if err := c.InfoSync(context.Background(), "累计先保存", nil); err == nil {
			t.Fatal("缺省测试 socket 未形成发送失败")
		}
		m.publishLogTotals()
		current, err := store.Read()
		if err != nil || len(current) != 1 || len(current[0].Components) != 1 ||
			current[0].LogTotals["rpc"].Info != 52 ||
			catalogLogCount(current[0].Components[0]) != 1 ||
			!current[0].Components[0].LastActiveAt.Equal(first[0].Components[0].LastActiveAt) {
			t.Fatalf("累计保存改变目录活动或丢失数量: %+v %v", current, err)
		}
	}()
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	final, err := store.Read()
	if err != nil || len(final) != 1 || len(final[0].Components) != 1 ||
		final[0].LogTotals["rpc"].Info != 52 || catalogLogCount(final[0].Components[0]) != 2 {
		t.Fatalf("两个后台任务最终保存相互覆盖: %+v %v", final, err)
	}
}

func TestLogTotalsFinalSaveFailureKeepsMetricFileAndHealth(t *testing.T) {
	capture := captureLogs(t)
	cfg := testConfig(t)
	cfg.File.Enabled = true
	m := totalsManager(t, cfg, preparedCatalogRoot(t))
	c := testComponent(t, m, "rpc")
	c.Healthy("service")
	if err := c.ErrorSync(context.Background(), "已保存基线", nil); err == nil {
		t.Fatal("缺省测试 socket 未形成发送失败")
	}
	m.publishLogTotals()
	func() {
		m.logTotals.saveMu.Lock()
		defer m.logTotals.saveMu.Unlock()
		if err := m.StartFile(); err != nil {
			t.Fatal(err)
		}
		if err := c.ErrorSync(context.Background(), "关闭前未保存增量", nil); err == nil {
			t.Fatal("缺省测试 socket 未形成发送失败")
		}
		path := m.logTotals.store.Path(cfg.Project, cfg.InstanceID)
		if err := os.WriteFile(path, []byte("{broken"), catalog.FileMode); err != nil {
			t.Fatal(err)
		}
	}()
	if err := m.Close(context.Background()); err != nil {
		t.Fatalf("累计故障改变原关闭返回契约: %v", err)
	}
	labels := map[string]string{
		"project": cfg.Project, "instance_id": cfg.InstanceID, "component": "rpc", "level": "error",
	}
	if !hasMetricSample(t, string(readSnapshot(t, cfg.File.OutputPath)), "syslogger_component_logs_total", labels, 1) {
		t.Fatal("最终文件没有保持最后成功累计")
	}
	for _, component := range []string{"rpc", diagnostic.ComponentName} {
		if currentRecord(t, m, component).State != int(StateHealthy) {
			t.Fatalf("累计保存故障改变健康结论: %s", component)
		}
	}
	if !strings.Contains(capture.String(), "保存或恢复日志累计失败") {
		t.Fatal("最终保存故障缺少独立诊断")
	}
}

func TestLogTotalsCountsAdmissionDuringConcurrentClose(t *testing.T) {
	captureLogs(t)
	cfg := testConfig(t)
	m := totalsManager(t, cfg, preparedCatalogRoot(t))
	c := testComponent(t, m, "rpc")
	var accepted atomic.Uint64
	if err := c.ErrorSync(context.Background(), "关闭前准入", nil); err == nil {
		t.Fatal("缺省测试 socket 未形成发送失败")
	}
	accepted.Add(1)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for index := 0; index < 8; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for index := 0; index < 100; index++ {
				err := c.ErrorSync(context.Background(), "并发关闭准入", nil)
				if !errors.Is(err, ErrClosed) {
					accepted.Add(1)
				}
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		<-start
		// 缺省 socket 可产生原有的关闭期间发送失败，此处核对接收截止的数量。
		_ = m.Close(context.Background())
	}()
	close(start)
	workers.Wait()
	if err := c.ErrorSync(context.Background(), "关闭后拒收", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("关闭后未拒收: %v", err)
	}
	totals, err := m.logTotals.store.LoadLogTotals(cfg.Project, cfg.InstanceID)
	if err != nil || totals["rpc"].Error != accepted.Load() {
		t.Fatalf("关闭竞争时的成功接收累计不符: %v accepted=%d err=%v", totals, accepted.Load(), err)
	}
	rejected, failed := c.logs.Counts()
	if rejected+accepted.Load() != 802 || failed != accepted.Load() {
		t.Fatalf("关闭拒收与已接收发送失败混淆: rejected=%d failed=%d accepted=%d", rejected, failed, accepted.Load())
	}
}
