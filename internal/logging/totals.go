package logging

// Totals 保存各原生日志等级的成功接收数量。
type Totals struct {
	Emergency uint64 `json:"emergency"`
	Alert     uint64 `json:"alert"`
	Critical  uint64 `json:"critical"`
	Error     uint64 `json:"error"`
	Warning   uint64 `json:"warning"`
	Notice    uint64 `json:"notice"`
	Info      uint64 `json:"info"`
	Debug     uint64 `json:"debug"`
}

// Add 合并同一组件的接收数量。
func (totals *Totals) Add(delta Totals) {
	totals.Emergency += delta.Emergency
	totals.Alert += delta.Alert
	totals.Critical += delta.Critical
	totals.Error += delta.Error
	totals.Warning += delta.Warning
	totals.Notice += delta.Notice
	totals.Info += delta.Info
	totals.Debug += delta.Debug
}

// Values 按原生 severity 0～7 返回八等级数量。
func (totals Totals) Values() [8]uint64 {
	return [8]uint64{
		totals.Emergency,
		totals.Alert,
		totals.Critical,
		totals.Error,
		totals.Warning,
		totals.Notice,
		totals.Info,
		totals.Debug,
	}
}

func (totals *Totals) increment(level Level) {
	switch level {
	case Emergency:
		totals.Emergency++
	case Alert:
		totals.Alert++
	case Critical:
		totals.Critical++
	case Error:
		totals.Error++
	case Warning:
		totals.Warning++
	case Notice:
		totals.Notice++
	case Info:
		totals.Info++
	case Debug:
		totals.Debug++
	}
}

// TakeTotals 取走待保存增量，后续日志在新批次累计。
func (q *Queue) TakeTotals() Totals {
	q.mu.Lock()
	defer q.mu.Unlock()
	totals := q.totals
	q.totals = Totals{}
	return totals
}

// RestoreTotals 将保存失败的增量合回接收期间产生的新批次。
func (q *Queue) RestoreTotals(totals Totals) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.totals.Add(totals)
}
