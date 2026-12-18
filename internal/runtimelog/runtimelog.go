// Package runtimelog 实现三类结构化运行日志的落盘：访问日志、代理日志、注册日志。
//
// 本包在系统中的位置：
//   - neko-tunnel 的代理链路记录 access（每次请求的成败/耗时/出口）与 proxy（出口拨号、选池等生命周期事件）；
//   - neko-server 的注册链路记录 register（节点注册/心跳/注销）；
//   - 与 internal/stats 的分工：stats 只做内存聚合统计，本包只做落盘流水，二者互不依赖。
//
// 设计取舍（来源 ProxyCat 仅作语义参考，不复用其 Python 代码，RULES G1）：
//   - 每条日志先写入有界通道，后台 goroutine 批量落盘，热路径只做一次非阻塞入队；
//   - 队列满时丢弃最旧事件并计数，绝不阻塞代理数据面；
//   - 三个类别各自独立文件与轮转，避免互相争抢；写文件用带锁的 *os.File。
//
// 并发安全：Logger 的所有导出方法可被多 goroutine 调用；Close 幂等。
package runtimelog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 日志类别，与落盘文件名一一对应。
type Category string

const (
	// CategoryAccess 记录每个代理请求的成败、客户端、上游出口、目标与耗时。
	CategoryAccess Category = "access"
	// CategoryProxy 记录代理生命周期事件（出口选择、拨号失败、隧道建立等）。
	CategoryProxy Category = "proxy"
	// CategoryRegister 记录节点注册、心跳、注销等生命周期事件。
	CategoryRegister Category = "register"
)

// 日志级别，字符串直接进入日志行。
type Level string

const (
	LevelInfo    Level = "INFO"
	LevelWarning Level = "WARNING"
	LevelError   Level = "ERROR"
)

// 日志格式常量，与 ProxyCat 访问日志语义对齐：
//
//	2026-12-17 13:57:40 INFO [成功] 客户端 192.0.2.10 上游 http://192.0.2.1:1114 目标 edge.microsoft.com:443 - 636957ms 状态 -
const (
	defaultTimeFormat = "2006-01-02 15:04:05"
	defaultFileName   = "NekoTunnel.log"
	defaultMaxBytes   = 10 * 1024 * 1024 // 单文件 10MB 后轮转
	defaultBackups    = 3                // 保留 3 个历史文件
	defaultQueueSize  = 4096             // 异步队列容量
)

// Event 是一条结构化运行日志。
//
// Category 决定写入哪个文件；Message 是已经渲染好的正文（由本包各 Record 方法生成），
// 调用方不应直接构造 Event 写入，除非需要自定义正文。
type Event struct {
	Category Category
	Level    string
	Message  string
}

// AccessRecord 描述一次代理访问的结果，用于渲染访问日志正文。
//
// 字段含义与样例日志逐项对应：
//   - ClientIP：客户端 TCP 对端 IP（经信任代理头修正后的值）；
//   - Upstream：选中的出口地址，如 http://198.51.100.20:18000；为空记为 "-"；
//   - Target：业务目标，如 edge.microsoft.com:443；
//   - Method：请求方法；无意义时传 "-"（SOCKS5 CONNECT 场景）；
//   - Duration：本次请求耗时；
//   - Status：HTTP 状态码；无则 0 渲染为 "-"；
//   - Success：成功为 true，渲染 INFO [成功]；失败为 WARNING [失败]；
//   - Reason：失败原因，成功时忽略。
type AccessRecord struct {
	ClientIP string
	Upstream string
	Target   string
	Method   string
	Duration time.Duration
	Status   int
	Success  bool
	Reason   string
}

// ProxyEvent 描述代理生命周期事件（启动/出口切换/连接关闭等），写入 proxy.log。
type ProxyEvent struct {
	Level   string
	Message string
}

// RegisterEvent 描述节点生命周期事件（注册/心跳/注销），写入 register.log。
type RegisterEvent struct {
	Level   string
	NodeID  string
	Event   string
	Detail  string
	Success bool
}

// Logger 是三类运行日志的聚合入口。
//
// 通过 New 创建后必须调用 Close 以刷盘；内部为每个类别维护独立队列与写 goroutine。
type Logger struct {
	mu      sync.Mutex
	closed  bool
	dir     string
	writers map[Category]*fileWriter
}

// New 创建 Logger，dir 为日志目录（不存在时自动创建）。
//
// 任一类别文件创建失败时返回错误，调用方应终止启动而非降级静默丢日志。
func New(dir string) (*Logger, error) {
	if strings.TrimSpace(dir) == "" {
		dir = defaultFileName
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir %q: %w", dir, err)
	}
	l := &Logger{dir: dir, writers: make(map[Category]*fileWriter)}
	for _, cat := range []Category{CategoryAccess, CategoryProxy, CategoryRegister} {
		w, err := newFileWriter(filepath.Join(dir, string(cat)+".log"))
		if err != nil {
			l.Close()
			return nil, fmt.Errorf("open %s log: %w", cat, err)
		}
		l.writers[cat] = w
	}
	return l, nil
}

// Access 记录一条访问日志，非阻塞（队列满时丢弃最旧事件）。
func (l *Logger) Access(r AccessRecord) {
	if l == nil {
		return
	}
	line := r.render()
	l.write(CategoryAccess, levelOf(r.Success), line)
}

// Proxy 记录一条代理生命周期事件，非阻塞。
func (l *Logger) Proxy(e ProxyEvent) {
	if l == nil {
		return
	}
	lvl := e.Level
	if lvl == "" {
		lvl = string(LevelInfo)
	}
	l.write(CategoryProxy, lvl, e.Message)
}

// Register 记录一条节点生命周期事件，非阻塞。
func (l *Logger) Register(e RegisterEvent) {
	if l == nil {
		return
	}
	lvl := e.Level
	if lvl == "" {
		lvl = levelOf(e.Success)
	}
	mark := "成功"
	if !e.Success {
		mark = "失败"
	}
	msg := fmt.Sprintf("[%s] 节点 %s %s %s", mark, e.NodeID, e.Event, e.Detail)
	l.write(CategoryRegister, lvl, msg)
}

// write 把一条事件入队；nil Logger 或已关闭时静默丢弃。
func (l *Logger) write(cat Category, level, message string) {
	if l == nil || message == "" {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	w := l.writers[cat]
	l.mu.Unlock()
	if w != nil {
		w.enqueue(fmt.Sprintf("%s %s %s", time.Now().Format(defaultTimeFormat), level, message))
	}
}

// Close 停止所有写 goroutine 并刷盘，幂等。
func (l *Logger) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	writers := make([]*fileWriter, 0, len(l.writers))
	for _, w := range l.writers {
		writers = append(writers, w)
	}
	l.mu.Unlock()
	for _, w := range writers {
		w.close()
	}
}

// levelOf 按成败选日志级别：成功 INFO，失败 WARNING。
func levelOf(success bool) string {
	if success {
		return string(LevelInfo)
	}
	return string(LevelWarning)
}

// render 把访问记录渲染为与 ProxyCat 样例一致的正文。
func (r AccessRecord) render() string {
	upstream := r.Upstream
	if upstream == "" {
		upstream = "-"
	}
	target := r.Target
	if target == "" {
		target = "-"
	}
	method := r.Method
	if method == "" {
		method = "-"
	}
	status := "-"
	if r.Status > 0 {
		status = fmt.Sprint(r.Status)
	}
	mark := "成功"
	if !r.Success {
		mark = "失败"
	}
	line := fmt.Sprintf("[%s] 客户端 %s 上游 %s 目标 %s %s %dms 状态 %s",
		mark, r.ClientIP, upstream, target, method, r.Duration.Milliseconds(), status)
	if !r.Success && r.Reason != "" {
		line += " 原因 " + r.Reason
	}
	return line
}

// fileWriter 负责单个日志文件的异步批量写入与轮转。
type fileWriter struct {
	path    string
	mu      sync.Mutex
	file    *os.File
	size    int64
	queue   chan string
	stop    chan struct{} // close(stop) 通知 loop 退出，只由 close 关闭一次
	done    chan struct{} // loop 退出时关闭，表示排空与刷盘完成
	once    sync.Once
	dropped atomic.Uint64
}

// newFileWriter 打开（或创建）日志文件并启动后台写 goroutine。
func newFileWriter(path string) (*fileWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	w := &fileWriter{
		path: path, file: f, size: st.Size(),
		queue: make(chan string, defaultQueueSize),
		stop:  make(chan struct{}), done: make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

// enqueue 非阻塞入队；队列满时丢弃队首最旧事件并计数。
func (w *fileWriter) enqueue(line string) {
	select {
	case w.queue <- line:
	default:
		select {
		case <-w.queue:
			w.dropped.Add(1)
		default:
		}
		w.queue <- line
	}
}

// loop 后台聚合：每 200ms 或队列积压较多时批量写盘，降低 syscall 次数。
//
// 收到 stop 后进入排空模式：先把队列里剩余事件全部取出写盘再退出，
// 避免关闭瞬间 queue 与 stop 同时就绪时漏写（select 随机选择导致的竞态）。
func (w *fileWriter) loop() {
	defer close(w.done)
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	buf := make([]string, 0, 64)
	drain := func() {
		for {
			select {
			case line := <-w.queue:
				buf = append(buf, line)
			default:
				if len(buf) > 0 {
					w.flush(buf)
					buf = buf[:0]
				}
				return
			}
		}
	}
	for {
		select {
		case line := <-w.queue:
			buf = append(buf, line)
			if len(buf) >= 64 {
				w.flush(buf)
				buf = buf[:0]
			}
		case <-t.C:
			if len(buf) > 0 {
				w.flush(buf)
				buf = buf[:0]
			}
		case <-w.stop:
			drain()
			return
		}
	}
}

// flush 把一批日志写入文件，必要时按大小轮转。
func (w *fileWriter) flush(lines []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return
	}
	for _, line := range lines {
		need := int64(len(line) + 1)
		if w.size+need > defaultMaxBytes {
			w.rotateLocked()
		}
		n, err := w.file.WriteString(line + "\n")
		if err == nil {
			w.size += int64(n)
		}
	}
	_ = w.file.Sync()
}

// rotateLocked 关闭当前文件并按 .1/.2/.3 轮转；调用方须持有 mu。
func (w *fileWriter) rotateLocked() {
	_ = w.file.Close()
	for i := defaultBackups; i >= 1; i-- {
		src := w.path
		if i > 1 {
			src = fmt.Sprintf("%s.%d", w.path, i-1)
		}
		dst := fmt.Sprintf("%s.%d", w.path, i)
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, dst)
		}
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		// 轮转失败时退化为追加到原文件句柄的重建尝试；极端情况下放弃本日志。
		w.file, _ = os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		w.size = 0
		return
	}
	w.file = f
	w.size = 0
}

// close 停止写 goroutine、刷盘并关闭文件，幂等。
func (w *fileWriter) close() {
	w.once.Do(func() {
		close(w.stop)
		<-w.done
		w.mu.Lock()
		if w.file != nil {
			_ = w.file.Sync()
			_ = w.file.Close()
			w.file = nil
		}
		w.mu.Unlock()
	})
}

// Dropped 返回因队列满被丢弃的事件数，便于观测日志管道健康度。
func (l *Logger) Dropped(cat Category) uint64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	w := l.writers[cat]
	l.mu.Unlock()
	if w == nil {
		return 0
	}
	return w.dropped.Load()
}

// CategoryAll 表示查询全部日志类别。
const CategoryAll Category = "all"

const (
	// maxQueryBytes 是单个日志文件最多读取的尾部字节数，避免面板拖取超大文件。
	maxQueryBytes = 512 * 1024
	// defaultQueryLimit / maxQueryLimit 约束面板单次返回的日志条数。
	defaultQueryLimit = 200
	maxQueryLimit     = 1000
)

// LogQuery 描述一次日志查询条件。
type LogQuery struct {
	Category Category // 为空或 CategoryAll 表示全部；其余必须是三个已知类别之一
	Level    string   // 为空表示全部级别，按大小写不敏感匹配
	Keyword  string   // 正文子串过滤，大小写不敏感；为空表示不过滤
	Limit    int      // 最多返回条数，<=0 用 200，上限 1000
}

// LogEntry 是一条可展示的日志。
type LogEntry struct {
	Time     string   `json:"time"`
	Category Category `json:"category"`
	Level    string   `json:"level"`
	Message  string   `json:"message"`
}

// Query 读取日志文件尾部并按条件过滤，返回按时间正序排列的最近若干条日志。
//
// 只读取尾部固定字节且类别走白名单校验，调用方无法指定文件路径，避免路径穿越；
// 文件不存在、被轮转或正在被写入时均安全跳过，不阻塞日志落盘。
func (l *Logger) Query(q LogQuery) []LogEntry {
	if l == nil {
		return []LogEntry{}
	}
	if q.Category != "" && q.Category != CategoryAll &&
		q.Category != CategoryAccess && q.Category != CategoryProxy && q.Category != CategoryRegister {
		return []LogEntry{}
	}
	l.mu.Lock()
	dir := l.dir
	l.mu.Unlock()

	// 当前日志级别无 CRITICAL，面板该档等价收敛到 ERROR。
	level := q.Level
	if strings.EqualFold(level, "CRITICAL") {
		level = string(LevelError)
	}
	cats := []Category{CategoryAccess, CategoryProxy, CategoryRegister}
	if q.Category != "" && q.Category != CategoryAll {
		cats = []Category{q.Category}
	}
	entries := make([]LogEntry, 0)
	for _, cat := range cats {
		for _, path := range logFilePaths(dir, cat) {
			for _, line := range tailLines(path, maxQueryBytes) {
				e, ok := parseLogLine(line, cat)
				if !ok {
					continue
				}
				if level != "" {
					// IMPORTANT 表示"重要及以上"：除 INFO 外的级别都保留。
					if strings.EqualFold(level, "IMPORTANT") {
						if strings.EqualFold(e.Level, string(LevelInfo)) {
							continue
						}
					} else if !strings.EqualFold(e.Level, level) {
						continue
					}
				}
				if q.Keyword != "" && !strings.Contains(strings.ToLower(e.Message), strings.ToLower(q.Keyword)) {
					continue
				}
				entries = append(entries, e)
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Time < entries[j].Time })
	limit := q.Limit
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	if limit > maxQueryLimit {
		limit = maxQueryLimit
	}
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	return entries
}

// Counts 统计三类日志尾部的行数，供面板分类徽标展示。
func (l *Logger) Counts() map[Category]int {
	out := map[Category]int{CategoryAccess: 0, CategoryProxy: 0, CategoryRegister: 0}
	if l == nil {
		return out
	}
	l.mu.Lock()
	dir := l.dir
	l.mu.Unlock()
	for _, cat := range []Category{CategoryAccess, CategoryProxy, CategoryRegister} {
		n := 0
		for _, path := range logFilePaths(dir, cat) {
			for _, line := range tailLines(path, maxQueryBytes) {
				if strings.TrimSpace(line) != "" {
					n++
				}
			}
		}
		out[cat] = n
	}
	return out
}

// logFilePaths 返回某类别的当前文件与轮转文件路径，由旧到新。
func logFilePaths(dir string, cat Category) []string {
	base := filepath.Join(dir, string(cat)+".log")
	paths := make([]string, 0, defaultBackups+1)
	for i := defaultBackups; i >= 1; i-- {
		paths = append(paths, fmt.Sprintf("%s.%d", base, i))
	}
	return append(paths, base)
}

// tailLines 读取文件末尾 maxBytes 字节并按行切分，丢弃可能被截断的首行。
func tailLines(path string, maxBytes int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return nil
	}
	off := st.Size() - int64(maxBytes)
	if off < 0 {
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if off > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	return lines
}

// parseLogLine 解析 "2006-01-02 15:04:05 LEVEL message" 格式的日志行。
func parseLogLine(line string, cat Category) (LogEntry, bool) {
	parts := strings.SplitN(line, " ", 4)
	if len(parts) < 4 {
		return LogEntry{}, false
	}
	timeStr := parts[0] + " " + parts[1]
	if _, err := time.Parse(defaultTimeFormat, timeStr); err != nil {
		return LogEntry{}, false
	}
	return LogEntry{
		Time: timeStr, Category: cat,
		Level: strings.ToUpper(parts[2]), Message: parts[3],
	}, true
}
