package catalog

import (
	"errors"
	"os"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/mctxyz/syslogger/internal/logging"
)

func TestLogTotalsShareInstanceWithoutChangingActivity(t *testing.T) {
	store := Store{Root: preparedRoot(t)}
	totals, err := store.LoadLogTotals("p", "i")
	if err != nil || totals == nil || len(totals) != 0 {
		t.Fatalf("首次累计基线不符: %v %v", totals, err)
	}
	if _, err := os.Stat(store.Path("p", "i")); !os.IsNotExist(err) {
		t.Fatalf("只读恢复建立了实例文件: %v", err)
	}
	at := time.Now().UTC()
	directory := activeFixture(Instance{
		Project: "p", InstanceID: "i",
		Components: []Component{{Name: "rpc", Description: "RPC"}},
	}, at)
	if err := store.Merge(directory, at); err != nil {
		t.Fatal(err)
	}
	want := map[string]logging.Totals{
		"rpc": {Error: 12, Warning: 30, Info: 100},
	}
	if err := store.SaveLogTotals("p", "i", want); err != nil {
		t.Fatal(err)
	}
	instances, err := store.Read()
	if err != nil || len(instances) != 1 || !reflect.DeepEqual(instances[0].Components, directory.Components) {
		t.Fatalf("累计保存改变目录活动: %+v %v", instances, err)
	}
	if !reflect.DeepEqual(instances[0].LogTotals, want) {
		t.Fatalf("累计未保存到实例: %+v", instances[0])
	}
	later := at.Add(time.Minute)
	if err := store.Merge(activeFixture(directory, later), later); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadLogTotals("p", "i")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("目录更新覆盖了累计: %v %v", got, err)
	}
}

func TestConcurrentDirectoryAndTotalsUpdates(t *testing.T) {
	store := Store{Root: preparedRoot(t)}
	at := time.Now().UTC()
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		for index := 0; index < 30; index++ {
			delta := activeFixture(Instance{
				Project: "p", InstanceID: "i",
				Components: []Component{{Name: "rpc"}},
			}, at)
			if err := store.Merge(delta, at); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() {
		defer workers.Done()
		for count := uint64(1); count <= 30; count++ {
			if err := store.SaveLogTotals("p", "i", map[string]logging.Totals{"rpc": {Error: count}}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	workers.Wait()
	instances, err := store.Read()
	if err != nil || len(instances) != 1 || len(instances[0].Components) != 1 {
		t.Fatalf("共享文件不完整: %+v %v", instances, err)
	}
	if componentCount(instances[0].Components[0]) != 30 || instances[0].LogTotals["rpc"].Error != 30 {
		t.Fatalf("目录与累计交错保存丢失数据: %+v", instances[0])
	}
}

func TestPruneKeepsLogTotalsAfterDirectoryExpiry(t *testing.T) {
	store := Store{Root: preparedRoot(t)}
	now := time.Now().UTC()
	old := now.AddDate(-2, 0, 0)
	if err := store.Merge(activeFixture(Instance{
		Project: "p", InstanceID: "i", Components: []Component{{Name: "rpc"}},
	}, old), old); err != nil {
		t.Fatal(err)
	}
	want := map[string]logging.Totals{"rpc": {Error: 42}}
	if err := store.SaveLogTotals("p", "i", want); err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(now); err != nil {
		t.Fatal(err)
	}
	instances, err := store.Read()
	if err != nil || len(instances) != 1 || len(instances[0].Components) != 0 {
		t.Fatalf("目录过期规则不符: %+v %v", instances, err)
	}
	got, err := store.LoadLogTotals("p", "i")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("目录清理丢失全时段累计: %v %v", got, err)
	}
}

func TestLogTotalsReadIgnoresExtraFieldsAndDefaultsOldFiles(t *testing.T) {
	store := Store{Root: preparedRoot(t)}
	at := time.Now().UTC()
	delta := activeFixture(Instance{Project: "p", InstanceID: "i", Components: []Component{{Name: "rpc"}}}, at)
	if err := store.Merge(delta, at); err != nil {
		t.Fatal(err)
	}
	path := store.Path("p", "i")
	for _, test := range []struct {
		content string
		want    uint64
	}{
		{content: `{"project":"p","instance_id":"i","extra":{"value":true},"components":[{"name":"rpc","extra":"ok"}]}`},
		{content: `{"project":"p","instance_id":"i","log_totals":{"rpc":{"error":9,"extra":"ok"}}}`, want: 9},
	} {
		if err := os.WriteFile(path, []byte(test.content), FileMode); err != nil {
			t.Fatal(err)
		}
		totals, err := store.LoadLogTotals("p", "i")
		if err != nil || totals["rpc"].Error != test.want {
			t.Fatalf("扩展字段或旧格式缺省处理不符: %v %v", totals, err)
		}
	}
	for _, content := range []string{
		`{"project":"other","instance_id":"i"}`,
		`{"project":"p","instance_id":"i","log_totals":{"rpc":{"error":-1}}}`,
		`{"project":"p","instance_id":"i","log_totals":{"rpc":{"error":"bad"}}}`,
		`{"project":"p","instance_id":"i"} {}`,
	} {
		if err := os.WriteFile(path, []byte(content), FileMode); err != nil {
			t.Fatal(err)
		}
		if _, err := store.LoadLogTotals("p", "i"); err == nil {
			t.Fatalf("未报告无效累计内容: %s", content)
		}
	}
}

func TestLogTotalsRequirePreparedRootPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 目录权限")
	}
	root := t.TempDir()
	store := Store{Root: root}
	if _, err := store.LoadLogTotals("p", "i"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("未初始化权限被当作可信基线: %v", err)
	}
	if err := store.SaveLogTotals("p", "i", map[string]logging.Totals{"rpc": {Error: 1}}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("累计写入使用了未初始化权限: %v", err)
	}
	if err := os.Chmod(root, DirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLogTotals("p", "i", map[string]logging.Totals{"rpc": {Error: 1}}); err != nil {
		t.Fatal(err)
	}
	totals, err := store.LoadLogTotals("p", "i")
	if err != nil || totals["rpc"].Error != 1 {
		t.Fatalf("权限准备后未恢复累计: %v %v", totals, err)
	}
}
