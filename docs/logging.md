# 日志发送与检索

SDK 按组件发送结构化日志，身份来自[管理器和组件注册](sdk.md#身份与注册)。Linux 默认使用专用 journal，主机准备见[部署说明](journal.md)。

## 异步日志与事件格式

普通异步方法为 `Emergency、Alert、Critical、Error、Warning、Notice、Info、Debug`，对应原生 severity 0～7。方法接收 `(message string, fields Fields)`，无返回值，字段可传 nil。`Fields` 是以 `map[string]any` 为底层类型的结构化业务字段类型，调用方使用 `syslogger.Fields` 构造字段；八级事件统一提交，等级过滤交由设备日志服务配置，进程退出由业务管理。

```go
const rpcConnection syslogger.HealthName = "connection"

rpc.Info("RPC 已连接", syslogger.Fields{
    "endpoint": "primary",
})
rpc.Healthy(rpcConnection)
```

日志与业务健康状态分别调用，健康维护的启用方式见[健康与指标](metrics.md)。日志正文示例：

```json
{"timestamp":"2026-10-22T08:00:00Z","level":"error","project":"contract-listener","instance_id":"common","component":"rpc","message":"RPC 请求超时","fields":{"error":"context deadline exceeded","duration_ms":3000}}
```

正文实际为单行 JSON，时间为 UTC RFC3339Nano，等级为小写名称。顶层 error 字段使用 Error() 文本，nil 或空字段省略 fields。编码在调用线程完成，调用期间字段由业务保证无并发修改；返回后修改原字段不会改变已编码日志。出口使用 LOG_USER facility 和真实 severity，`SYSLOG_IDENTIFIER`／syslog tag 来自项目名；项目 tag 中的空白和控制字符规范化为下划线，JSON 身份保留原文。

日志编码复用项目锁定的 `go-json v0.12.0`，保留默认 HTML 转义、UTF-8 规范化及 map 键排序，业务字段可使用标准 `json.Marshaler`、`encoding.TextMarshaler`。该版本还支持 `go-json/jsontext` 的 `MarshalJSONTo`，按上游规则优先于 `MarshalJSON` 调用；极深嵌套、指针 map 键及非法自定义 JSON 的细节见[上游兼容说明](https://github.com/goccy/go-json/tree/v0.12.0#features)。使用这些扩展或边界类型的接入方应按锁定编码器的规则验收。

编码器生成的错误使用 `go-json` 的具体类型；同步方法的调用方使用 `errors.As` 时，应匹配该包对应的错误类型。自定义 `MarshalJSON` 返回的业务错误仍可通过 `errors.Is` 沿原因链识别。

## 日志入口与协议

Linux 默认按 severity 选择 `/run/systemd/journal.<namespace>/socket` 的原生 journal 入口：debug 使用 `mct-syslogger-debug`，info/notice 使用 `mct-syslogger-info`，warning 使用 `mct-syslogger-warning`，error/critical/alert/emergency 使用 `mct-syslogger-error`。每条只写一个空间，保留真实 `PRIORITY`、`SYSLOGGER_PROJECT`、`SYSLOGGER_INSTANCE_ID`、`SYSLOGGER_COMPONENT` 及完整 JSON `MESSAGE`。身份中的换行使用原生二进制字段编码，大消息在数据报超限时通过密封的匿名内存文件传递。SDK 拥有连接，连接和写入各使用一秒等待上限；普通异步调用线程只编码和入队。

专用命名空间由管理员在 systemd 245+ 主机上预先启用，独立管理存储和轮转，部署步骤见[专用 journal 配置](journal.md)。默认入口不可连接时按发送失败处理，不自动转写默认 journal 或系统 syslog，原生 `log` 故障诊断继续保留。其他平台的默认发送返回不支持错误，可通过显式 `SyslogSocketPath` 接入独立传统 syslog 服务；自定义入口的隔离和转发策略由部署方保证。

`SyslogSocketPath` 可指定部署或隔离测试的传统 syslog 路径，各等级组独立连接同一路径，按 Unix datagram、stream 顺序连接；原生 journal socket 使用默认配置接入，不能填入这个传统协议选项。异步连接延迟到对应等级组首次发送，同一组件最多持有四个成功连接，发送失败只释放该组连接，后续同组事件重连。显式共用路径时，服务端接收资源仍然共享。设备负责实际留存、过滤、限流及中心转发，提交 Debug 不保证最终可查询。标准库 `log` 仍承担独立故障诊断和无效组件句柄兜底，默认写入 stderr，被宿主收集后可能进入默认系统日志。

## 队列与发送失败

每组件按现有 journal 等级组拥有四条独立发送管线，每条包含有缓冲 channel 组成的指针 FIFO、固定发送任务和独立连接：

| 等级组 | 业务等级 |
| --- | --- |
| debug | Debug |
| info | Info、Notice |
| warning | Warning |
| error | Error、Critical、Alert、Emergency |

四组并发发送，某组连接或写入等待只占用自己的发送任务。各组独占缓冲，组内保持发送尝试 FIFO，组间及 journald 接收与落盘不承诺全局顺序。每组件另有一个轻量收尾任务，等待四组及已接收同步调用全部完成后发布组件完成信号。

每组发送任务还独占协议暂存缓冲，写入完成后复用，退出后释放。单组最多保留 64 KiB 暂存容量；更大的消息仍完整发送，发送完成或失败后释放该大块暂存分配。正文、固定协议头和同步调用均与各组暂存空间独立，这个留存上限不改变日志大小或队列容量。

`Config.DefaultQueueCapacity` 为管理器设置每组件各组的默认容量，零值为**每组 512**，每组件默认共 2048 个缓冲槽位；合法范围为每组 1～4096，`New` 和 `SafeNew` 均可配置。`New` 拒绝非法默认容量，`SafeNew` 回退每组 512 并记录配置纠正。

`Register(ComponentConfig)` 按 `Name` 建立组件，`Description` 用于日志名称目录展示。`QueueCapacity` 指定该组件每组的容量，为 1～4096 时使用原值，零值及其他值采用管理器默认容量。容量固定在组件生命周期内，最多另有每组一条异步在途记录，日志正文按实际接收分配。例如：

```go
manager := syslogger.SafeNew(syslogger.Config{
    Project: "demo",
    DefaultQueueCapacity: 1024,
})
rpc, err := manager.Register(syslogger.ComponentConfig{
    Name: "rpc",
    Description: "区块与日志获取",
})
if err != nil {
    return err
}
rpc.Info("组件已注册", nil)
```

上例为 rpc 的四组各分配 1024 个缓冲槽位。**容量迁移：原来的组件单队列容量现在按每组解释，已有显式配置的总缓冲槽位变为原来的四倍**；需要保持原总条数时，调用方应调整容量配置。

某组队满时立即拒收该组的新日志，更新组件汇总拒收 Counter 并通过标准日志诊断，其他组容量及已有 FIFO 记录保持原状。Warning／Error 自身队满或接收端故障仍可能导致交付失败。发送成功只表示本机 socket 写入成功，中心接收和持久化由设备日志链路管理。

普通异步调用的编码失败、队满或管理器关闭后拒收，通过标准库 `log.Printf` 输出独立诊断，并累计组件拒收次数；提交诊断按组件各等级组每秒最多输出一次，Counter 保留全部次数。后台各组独立限流连接或写入失败诊断，累计组件发送失败 Counter，失败条目即放弃。连接恢复服务后续日志，不重放失败记录。本机连接及写入等待各受有限超时约束，业务前台仍承担编码和必要的标准日志输出成本，库不承诺硬实时调用上限。

各组件还默认按八个真实等级维护全时段成功接收量：异步成功入队、同步通过接收检查时计数，后续交付失败或关闭放弃不回减。累计与三小时目录窗口分别维护，复用原实例文件，每 10 秒保存后通过 `syslogger_component_logs_total` 发布，正常关闭最终保存。故障及时间段查询见[全时段日志累计](metrics.md#全时段日志累计)。

普通异步方法在空组件句柄及缺少管理器时通过标准日志输出原有句柄警告，下一行输出采用相同事件格式的单行 JSON，保留等级、时间、消息及业务字段。此时项目和实例身份使用空字符串，组件名称存在时保留；警告与事件使用同一次 `log.Printf` 输出。业务字段编码失败时保留句柄警告，并在下一行输出编码失败原因。

## 同步日志

八个等级分别提供 `EmergencySync、AlertSync、CriticalSync、ErrorSync、WarningSync、NoticeSync、InfoSync、DebugSync`，签名统一为 `(ctx context.Context, message string, fields Fields) error`。同步方法使用相同身份、JSON 编码和 journal／syslog 协议，每次建立独立短连接，在当前调用中完成发送尝试并关闭连接，适用于退出前的关键事件。

同步调用直接发送，普通队列容量不影响其接收；它可以先于积压记录发送，并发同步调用之间也不承诺顺序。`ctx` 必须非 nil，可取消连接和写入；未设置更短期限时，连接和写入仍各受一秒上限约束。JSON 编码及匿名内存文件的准备不承诺硬实时取消。返回 nil 仅表示写入本机 socket，不代表 journald 持久化或中心接收。

编码、无效上下文、预先取消或关闭拒收累计接收前拒收次数；通过接收检查后的连接、写入或取消失败累计发送失败次数。同步调用直接返回错误，由业务处理诊断和退出。关闭后的调用返回 `ErrClosed`；已接收调用纳入 `Close` 等待，关闭期限到达时中断同步发送。普通异步方法和业务健康状态保持原有行为。

```go
ctx, cancel := context.WithTimeout(context.Background(), time.Second)
err := rpc.ErrorSync(ctx, "无法继续运行", syslogger.Fields{"error": cause})
cancel()
if err != nil {
    fmt.Fprintf(os.Stderr, "无法继续运行；日志发送失败：%v\n", err)
}
os.Exit(1)
```

退出由业务显式调用；`os.Exit` 不执行 defer，需要完整收尾时，应在退出前使用新的有效上下文调用 `manager.Close`。同步调用只交付本条日志，不负责排空普通队列或立即保存目录活动。

## 日志检索

[mct-syslogger](../tools/mct-syslogger) 提供独立 Go 命令，支持项目／实例／组件目录、日志过滤、实时跟踪、彩色输出和 JSON 输出。在仓库根目录编译运行：

```sh
go build -o tools/bin/mct-syslogger ./tools/mct-syslogger
./tools/bin/mct-syslogger --list
./tools/bin/mct-syslogger -p contract-listener -i local-a -c rpc -s=-2h -k '超时'
```

CLI 使用一个 `journalctl --namespace='*'`，以精确 `_NAMESPACE` 匹配限定所选等级对应的四空间，再追加三个身份和 `PRIORITY` 原生索引条件。journalctl 原生交错读取并按收录时间组织记录，CLI 继续复核 JSON 正文并处理关键词、匹配条数和输出。通配入口会枚举可访问的 namespace，返回范围由精确条件限定。身份筛选依赖原生字段，传统 syslog 出口的记录不具备这些索引；外部采集转发时也应保留三个身份字段。SDK、CLI 和主机入口需配套更新，见[迁移说明](journal.md#升级与手动清理旧空间)。

编译使用 Go 1.23+，日志查询运行环境为 Linux、systemd 245+ 和 journalctl。Release 下载、安装与完整参数见[工具说明](../tools/README.md)。
