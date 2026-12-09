// 镜像测试应用：用于验证自托管平台的无状态 / 持久化存储场景。
//
// 环境变量：
//   PORT      监听端口，默认 8080
//   DATA_DIR  持久化目录，默认 /data（部署时把卷挂到这里）
package main

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	startedAt   = time.Now()
	hostname, _ = os.Hostname()
	instanceID  = fmt.Sprintf("%s-%d", hostname, startedAt.UnixNano()%100000)

	mu          sync.Mutex
	memCounter  int64
	memNotes    []Note
	dataDir     = envOr("DATA_DIR", "/data")
	counterFile string
	notesFile   string
)

type Note struct {
	Time string `json:"time"`
	Text string `json:"text"`
	From string `json:"from"`
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// ---------- 持久化 ----------

func readDiskCounter() int64 {
	b, err := os.ReadFile(counterFile)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func writeDiskCounter(n int64) error {
	tmp := counterFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(n, 10)+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, counterFile)
}

func readNotes() []Note {
	f, err := os.Open(notesFile)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Note
	dec := json.NewDecoder(f)
	for {
		var n Note
		if err := dec.Decode(&n); err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}

func appendNote(n Note) error {
	f, err := os.OpenFile(notesFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, _ := json.Marshal(n)
	_, err = f.Write(append(b, '\n'))
	return err
}

// dataDirInfo 判断 DATA_DIR 是否可写，以及它是否是独立挂载点（挂了卷）。
func dataDirInfo() (writable bool, mounted bool, errMsg string) {
	probe := filepath.Join(dataDir, ".write-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
		return false, false, err.Error()
	}
	os.Remove(probe)
	writable = true

	var a, b syscall.Stat_t
	if err := syscall.Stat(dataDir, &a); err != nil {
		return writable, false, err.Error()
	}
	if err := syscall.Stat(filepath.Dir(dataDir), &b); err == nil {
		mounted = a.Dev != b.Dev
	}
	return
}

// ---------- HTTP ----------

type Status struct {
	Hostname       string `json:"hostname"`
	InstanceID     string `json:"instanceId"`
	StartedAt      string `json:"startedAt"`
	UptimeSeconds  int64  `json:"uptimeSeconds"`
	MemoryCounter  int64  `json:"memoryCounter"`
	DiskCounter    int64  `json:"diskCounter"`
	DataDir        string `json:"dataDir"`
	DataDirWrite   bool   `json:"dataDirWritable"`
	DataDirMounted bool   `json:"dataDirIsMountPoint"`
	DataDirError   string `json:"dataDirError,omitempty"`
	DiskNotes      int    `json:"diskNotes"`
	MemoryNotes    int    `json:"memoryNotes"`
}

func status() Status {
	mu.Lock()
	defer mu.Unlock()
	w, m, e := dataDirInfo()
	return Status{
		Hostname:       hostname,
		InstanceID:     instanceID,
		StartedAt:      startedAt.Format(time.RFC3339),
		UptimeSeconds:  int64(time.Since(startedAt).Seconds()),
		MemoryCounter:  memCounter,
		DiskCounter:    readDiskCounter(),
		DataDir:        dataDir,
		DataDirWrite:   w,
		DataDirMounted: m,
		DataDirError:   e,
		DiskNotes:      len(readNotes()),
		MemoryNotes:    len(memNotes),
	}
}

func wantJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json") || r.URL.Query().Get("format") == "json"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, "ok\n")
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	s := status()
	if wantJSON(r) {
		writeJSON(w, 200, s)
		return
	}
	renderPage(w, s, "")
}

func handleIncr(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	memCounter++
	d := readDiskCounter() + 1
	err := writeDiskCounter(d)
	mu.Unlock()
	if err != nil {
		http.Error(w, "写入持久化计数失败: "+err.Error(), 500)
		return
	}
	if wantJSON(r) {
		writeJSON(w, 200, status())
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func handleReset(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	memCounter = 0
	memNotes = nil
	err := os.Remove(counterFile)
	if err != nil && !os.IsNotExist(err) {
		mu.Unlock()
		http.Error(w, err.Error(), 500)
		return
	}
	err = os.Remove(notesFile)
	mu.Unlock()
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, err.Error(), 500)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func handleNotes(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		text := strings.TrimSpace(r.FormValue("text"))
		if text == "" {
			var body struct {
				Text string `json:"text"`
			}
			json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
			text = strings.TrimSpace(body.Text)
		}
		if text == "" {
			http.Error(w, "text 不能为空", 400)
			return
		}
		n := Note{Time: time.Now().Format(time.RFC3339), Text: text, From: instanceID}
		mu.Lock()
		memNotes = append(memNotes, n)
		err := appendNote(n)
		mu.Unlock()
		if err != nil {
			http.Error(w, "写入笔记失败: "+err.Error(), 500)
			return
		}
		if wantJSON(r) {
			writeJSON(w, 201, n)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	mu.Lock()
	disk := readNotes()
	mem := append([]Note(nil), memNotes...)
	mu.Unlock()
	writeJSON(w, 200, map[string]any{"disk": disk, "memory": mem})
}

func renderPage(w http.ResponseWriter, s Status, msg string) {
	mu.Lock()
	disk := readNotes()
	mem := append([]Note(nil), memNotes...)
	mu.Unlock()

	mountTxt := "否（数据在容器自身文件系统里，重建后会丢失）"
	if s.DataDirMounted {
		mountTxt = "是（检测到独立挂载点，通常说明挂了持久卷）"
	}
	writeTxt := "可写"
	if !s.DataDirWrite {
		writeTxt = "不可写：" + s.DataDirError
	}

	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>镜像测试 · 存储验证</title>
<style>
body{font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;max-width:820px;margin:32px auto;padding:0 16px;color:#222;line-height:1.6}
h1{font-size:22px;margin-bottom:4px} .sub{color:#666;margin-top:0}
table{border-collapse:collapse;width:100%;margin:16px 0} td,th{border:1px solid #ddd;padding:8px 10px;text-align:left;font-size:14px}
th{background:#f6f6f6;width:34%}
.num{font-size:28px;font-weight:600}
form{display:inline}
button{font-size:15px;padding:8px 16px;border-radius:6px;border:1px solid #888;background:#fff;cursor:pointer;margin:4px 6px 4px 0}
button.primary{background:#2563eb;color:#fff;border-color:#2563eb}
input[type=text]{font-size:15px;padding:8px;border:1px solid #aaa;border-radius:6px;width:60%}
.cols{display:flex;gap:16px;flex-wrap:wrap}.cols>div{flex:1;min-width:260px}
ul{padding-left:18px} li{font-size:14px}
code{background:#f3f3f3;padding:1px 5px;border-radius:4px}
.hint{background:#fffbeb;border:1px solid #fde68a;padding:10px 14px;border-radius:8px;font-size:14px}
</style></head><body>`)
	fmt.Fprintf(&b, `<h1>镜像测试应用</h1><p class="sub">实例 <code>%s</code>，启动于 %s，已运行 %d 秒</p>`,
		html.EscapeString(s.InstanceID), html.EscapeString(s.StartedAt), s.UptimeSeconds)

	b.WriteString(`<table>
<tr><th>项目</th><th>内存（无状态，重启即丢）</th><th>磁盘（持久化目录）</th></tr>`)
	fmt.Fprintf(&b, `<tr><th>计数器</th><td class="num">%d</td><td class="num">%d</td></tr>`, s.MemoryCounter, s.DiskCounter)
	fmt.Fprintf(&b, `<tr><th>笔记条数</th><td>%d</td><td>%d</td></tr>`, s.MemoryNotes, s.DiskNotes)
	b.WriteString(`</table>`)

	fmt.Fprintf(&b, `<table>
<tr><th>主机名</th><td><code>%s</code></td></tr>
<tr><th>持久化目录 DATA_DIR</th><td><code>%s</code></td></tr>
<tr><th>目录是否可写</th><td>%s</td></tr>
<tr><th>目录是否为挂载点</th><td>%s</td></tr>
</table>`, html.EscapeString(s.Hostname), html.EscapeString(s.DataDir), html.EscapeString(writeTxt), mountTxt)

	b.WriteString(`<form method="post" action="/incr"><button class="primary" type="submit">两个计数器 +1</button></form>
<form method="post" action="/reset" onsubmit="return confirm('清空磁盘计数和全部笔记？')"><button type="submit">清空</button></form>

<h3>写一条笔记（同时写入内存和磁盘）</h3>
<form method="post" action="/notes"><input type="text" name="text" placeholder="随便写点什么" required><button type="submit">保存</button></form>

<div class="cols"><div><h4>磁盘笔记</h4><ul>`)
	for i := len(disk) - 1; i >= 0; i-- {
		n := disk[i]
		fmt.Fprintf(&b, `<li>%s — %s</li>`, html.EscapeString(n.Time), html.EscapeString(n.Text))
	}
	b.WriteString(`</ul></div><div><h4>内存笔记</h4><ul>`)
	for i := len(mem) - 1; i >= 0; i-- {
		n := mem[i]
		fmt.Fprintf(&b, `<li>%s — %s</li>`, html.EscapeString(n.Time), html.EscapeString(n.Text))
	}
	b.WriteString(`</ul></div></div>

<div class="hint"><b>怎么验证：</b>点几次“+1”并写几条笔记，然后重启或重建 Pod。
<ul>
<li><b>无状态</b>：内存计数和内存笔记归零，实例 ID 变化。</li>
<li><b>持久化</b>：如果 <code>` + html.EscapeString(s.DataDir) + `</code> 挂了卷，磁盘计数和磁盘笔记保持不变；没挂卷则同样丢失。</li>
</ul>
接口：<code>GET /api/status</code>（JSON）、<code>POST /incr</code>、<code>GET|POST /notes</code>、<code>POST /reset</code>、<code>GET /healthz</code>。</div>
</body></html>`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, b.String())
}

func main() {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Printf("无法创建 DATA_DIR %s: %v（持久化功能不可用）", dataDir, err)
	}
	counterFile = filepath.Join(dataDir, "counter.txt")
	notesFile = filepath.Join(dataDir, "notes.jsonl")

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, status()) })
	mux.HandleFunc("/incr", methodOnly(http.MethodPost, handleIncr))
	mux.HandleFunc("/reset", methodOnly(http.MethodPost, handleReset))
	mux.HandleFunc("/notes", handleNotes)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		handleStatus(w, r)
	})

	port := envOr("PORT", "8080")
	log.Printf("listening on :%s, DATA_DIR=%s, instance=%s", port, dataDir, instanceID)
	srv := &http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func methodOnly(m string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != m {
			w.Header().Set("Allow", m)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h(w, r)
	}
}
