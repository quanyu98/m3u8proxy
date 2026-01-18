package proxy

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var (
	dbMu sync.Mutex // 保护文件读写

	authUser string
	authPass string
	dbFile   = "routes.json"
)

// RouteConfig 用于持久化存储的配置结构
type RouteConfig struct {
	Group         string `json:"group"`
	Name          string `json:"name"`
	Path          string `json:"path"`
	SourceURL     string `json:"source_url"`
	BufferSeconds int    `json:"buffer_seconds"`
	Order         int    `json:"order"`
	KeepAlive     bool   `json:"keep_alive"`
}

// SetRoutesDBPath 设置路由数据库路径
func SetRoutesDBPath(path string) {
	if path != "" {
		dbFile = path
	}
}

// SetManagerAuth 设置管理界面的认证信息
func SetManagerAuth(user, pass string) {
	authUser = user
	authPass = pass
}

// checkAuth 检查认证
func checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if authUser == "" {
		return true // 未启用认证
	}
	user, pass, ok := r.BasicAuth()
	if !ok || user != authUser || pass != authPass {
		w.Header().Set("WWW-Authenticate", `Basic realm="M3U8 Proxy Manager"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

// LoadRoutesFromDB 从本地 JSON 文件加载路由
func LoadRoutesFromDB() error {
	dbMu.Lock()
	defer dbMu.Unlock()

	f, err := os.Open(dbFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // 文件不存在则忽略
		}
		return err
	}
	defer f.Close()

	var routes []RouteConfig
	if err := json.NewDecoder(f).Decode(&routes); err != nil {
		return err
	}

	for _, rc := range routes {
		// 添加到内存，但不触发保存
		log.Printf("Loading route from DB: %s -> %s", rc.Path, rc.SourceURL)
		AddProxy(rc.Path, rc.SourceURL, rc.BufferSeconds, rc.Group, rc.Name, rc.Order, rc.KeepAlive)
	}
	return nil
}

// SaveRoutesToDB 将当前内存中的路由保存到 JSON 文件
func SaveRoutesToDB() error {
	dbMu.Lock()
	defer dbMu.Unlock()

	defaultServer.mu.RLock()
	var routes []RouteConfig
	for _, r := range defaultServer.Routes {
		routes = append(routes, RouteConfig{
			Group:         r.Group,
			Name:          r.Name,
			Path:          r.Path,
			SourceURL:     r.SourceURL,
			BufferSeconds: r.BufferSeconds,
			Order:         r.Order,
			KeepAlive:     r.KeepAlive,
		})
	}
	defaultServer.mu.RUnlock()

	// 排序以保证文件内容稳定
	sort.Slice(routes, func(i, j int) bool {
		return routes[i].Order < routes[j].Order
	})

	f, err := os.Create(dbFile)
	if err != nil {
		return err
	}
	defer f.Close()

	encoder := json.NewEncoder(f)
	encoder.SetIndent("", "  ")
	return encoder.Encode(routes)
}

// DeleteProxy 删除代理路由
func DeleteProxy(pathStr string) {
	defaultServer.mu.Lock()
	defer defaultServer.mu.Unlock()

	if route, ok := defaultServer.Routes[pathStr]; ok {
		// 停止 FFmpeg
		if route.FFmpegCmd != nil && route.FFmpegCmd.Process != nil {
			log.Printf("Stopping FFmpeg for %s", pathStr)
			route.FFmpegCmd.Process.Kill()
		}

		// 检查是否还有其他路由使用相同的 SourceURL
		// 如果有，则不能删除临时目录，因为它们共享同一个目录 (基于 SourceURL 的 hash)
		isShared := false
		for p, r := range defaultServer.Routes {
			if p != pathStr && r.SourceURL == route.SourceURL {
				isShared = true
				break
			}
		}

		// 只有在没有其他路由共享，且确实有输出目录时才清理
		if !isShared && route.FFmpegOutDir != "" {
			log.Printf("Cleaning up temp dir for %s: %s", pathStr, route.FFmpegOutDir)
			os.RemoveAll(route.FFmpegOutDir)
		}

		delete(defaultServer.Routes, pathStr)
		delete(defaultServer.RouteByID, route.ID)
	}
}

// registerManagerHandlers 注册管理相关的 HTTP 路由
func registerManagerHandlers(mux *http.ServeMux) {
	mux.HandleFunc("/dashboard", handleDashboard)
	mux.HandleFunc("/api/routes", handleRoutesAPI)
	mux.HandleFunc("/api/routes/reorder", handleRoutesReorder)
	mux.HandleFunc("/api/routes/import", handleRoutesImport)
	mux.HandleFunc("/iptv", handleIPTV)
	mux.HandleFunc("/tvm3u", handleTVM3U)
}

func handleDashboard(w http.ResponseWriter, r *http.Request) {
	if !checkAuth(w, r) {
		return
	}
	tmpl := template.Must(template.New("dashboard").Parse(dashboardHTML))
	tmpl.Execute(w, nil)
}

func handleRoutesAPI(w http.ResponseWriter, r *http.Request) {
	if !checkAuth(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		defaultServer.mu.RLock()
		var routes []RouteConfig
		for _, r := range defaultServer.Routes {
			routes = append(routes, RouteConfig{
				Group:         r.Group,
				Name:          r.Name,
				Path:          r.Path,
				SourceURL:     r.SourceURL,
				BufferSeconds: r.BufferSeconds,
				Order:         r.Order,
				KeepAlive:     r.KeepAlive,
			})
		}
		defaultServer.mu.RUnlock()

		sort.Slice(routes, func(i, j int) bool {
			if routes[i].Order != routes[j].Order {
				return routes[i].Order < routes[j].Order
			}
			return routes[i].Path < routes[j].Path
		})

		json.NewEncoder(w).Encode(routes)

	case http.MethodPost:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var rc RouteConfig
		if err := json.Unmarshal(body, &rc); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if rc.Path == "" || rc.SourceURL == "" {
			http.Error(w, "Path and SourceURL are required", http.StatusBadRequest)
			return
		}

		// 如果没有指定 Order，则优先复用旧顺序，否则追加到最后
		if rc.Order == 0 {
			defaultServer.mu.RLock()
			if old, ok := defaultServer.Routes[rc.Path]; ok && old.Order != 0 {
				rc.Order = old.Order
			}
			maxOrder := 0
			for _, r := range defaultServer.Routes {
				if r.Order > maxOrder {
					maxOrder = r.Order
				}
			}
			defaultServer.mu.RUnlock()
			if rc.Order == 0 {
				rc.Order = maxOrder + 1
			}
		}

		AddProxy(rc.Path, rc.SourceURL, rc.BufferSeconds, rc.Group, rc.Name, rc.Order, rc.KeepAlive)
		if err := SaveRoutesToDB(); err != nil {
			log.Printf("Failed to save DB: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))

	case http.MethodDelete:
		path := r.URL.Query().Get("path")
		if path == "" {
			http.Error(w, "path parameter required", http.StatusBadRequest)
			return
		}
		DeleteProxy(path)
		if err := SaveRoutesToDB(); err != nil {
			log.Printf("Failed to save DB: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleRoutesReorder(w http.ResponseWriter, r *http.Request) {
	if !checkAuth(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var paths []string
	if err := json.NewDecoder(r.Body).Decode(&paths); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	defaultServer.mu.Lock()
	for i, path := range paths {
		// 只有存在的路由才更新顺序
		if route, ok := defaultServer.Routes[path]; ok {
			route.Order = i + 1
		}
	}
	defaultServer.mu.Unlock()

	if err := SaveRoutesToDB(); err != nil {
		log.Printf("Failed to save DB: %v", err)
		http.Error(w, "Failed to save DB", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

func handleRoutesImport(w http.ResponseWriter, r *http.Request) {
	if !checkAuth(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var text string
	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		var req struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		text = req.Text
	} else {
		text = string(body)
	}

	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	firstDataLine := -1
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		firstDataLine = i
		break
	}

	if firstDataLine >= 0 {
		rdr := csv.NewReader(strings.NewReader(lines[firstDataLine]))
		rdr.TrimLeadingSpace = true
		rdr.FieldsPerRecord = -1
		rec, err := rdr.Read()
		if err == nil {
			for i := range rec {
				rec[i] = strings.ToLower(strings.TrimSpace(rec[i]))
			}
			if len(rec) >= 4 &&
				rec[0] == "group" &&
				(rec[1] == "name") &&
				(rec[2] == "path") &&
				(rec[3] == "url" || rec[3] == "source_url") {
				lines[firstDataLine] = ""
			}
		}
	}

	defaultServer.mu.RLock()
	existingOrder := make(map[string]int, len(defaultServer.Routes))
	existingKeepAlive := make(map[string]bool, len(defaultServer.Routes))
	maxOrder := 0
	for p, rt := range defaultServer.Routes {
		existingOrder[p] = rt.Order
		existingKeepAlive[p] = rt.KeepAlive
		if rt.Order > maxOrder {
			maxOrder = rt.Order
		}
	}
	defaultServer.mu.RUnlock()

	added := 0
	updated := 0
	failed := 0
	var errs []string

	nextOrder := maxOrder + 1
	for idx, line := range lines {
		raw := strings.TrimSpace(line)
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		rdr := csv.NewReader(strings.NewReader(raw))
		rdr.TrimLeadingSpace = true
		rdr.FieldsPerRecord = -1
		rec, err := rdr.Read()
		if err != nil {
			failed++
			errs = append(errs, fmt.Sprintf("第%d行解析失败：%v", idx+1, err))
			continue
		}
		for i := range rec {
			rec[i] = strings.TrimSpace(rec[i])
		}
		if len(rec) < 4 {
			failed++
			errs = append(errs, fmt.Sprintf("第%d行字段不足：需要 group,name,path,url,buffer_seconds", idx+1))
			continue
		}
		group := rec[0]
		name := rec[1]
		pathStr := rec[2]
		sourceURL := rec[3]

		if pathStr == "" || sourceURL == "" {
			failed++
			errs = append(errs, fmt.Sprintf("第%d行 path/url 不能为空", idx+1))
			continue
		}
		if !strings.HasPrefix(pathStr, "/") {
			pathStr = "/" + pathStr
		}

		bufferSeconds := 0
		if len(rec) >= 5 && strings.TrimSpace(rec[4]) != "" {
			v, err := strconv.Atoi(strings.TrimSpace(rec[4]))
			if err != nil {
				failed++
				errs = append(errs, fmt.Sprintf("第%d行 buffer_seconds 非数字：%s", idx+1, rec[4]))
				continue
			}
			if v < 0 {
				v = 0
			}
			bufferSeconds = v
		}

		order := 0
		if o, ok := existingOrder[pathStr]; ok && o > 0 {
			order = o
			updated++
		} else {
			order = nextOrder
			nextOrder++
			added++
		}

		keepAlive := false
		if k, ok := existingKeepAlive[pathStr]; ok {
			keepAlive = k
		}

		AddProxy(pathStr, sourceURL, bufferSeconds, group, name, order, keepAlive)
		existingOrder[pathStr] = order
	}

	if added+updated > 0 {
		if err := SaveRoutesToDB(); err != nil {
			http.Error(w, "Failed to save DB", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"added":   added,
		"updated": updated,
		"failed":  failed,
		"errors":  errs,
	})
}

func handleIPTV(w http.ResponseWriter, r *http.Request) {
	defaultServer.mu.RLock()
	var routes []*Route
	for _, rt := range defaultServer.Routes {
		routes = append(routes, rt)
	}
	defaultServer.mu.RUnlock()

	sort.Slice(routes, func(i, j int) bool {
		oi := routes[i].Order
		oj := routes[j].Order
		if oi <= 0 {
			oi = 1 << 30
		}
		if oj <= 0 {
			oj = 1 << 30
		}
		if oi != oj {
			return oi < oj
		}
		return routes[i].Path < routes[j].Path
	})

	baseURL := getBaseURL(r)
	var sb strings.Builder
	currentGroup := ""
	for _, rt := range routes {
		group := strings.TrimSpace(rt.Group)
		if group == "" {
			group = "默认"
		}
		if group != currentGroup {
			sb.WriteString(group)
			sb.WriteString(",#genre#\n")
			currentGroup = group
		}
		name := strings.TrimSpace(rt.Name)
		if name == "" {
			name = strings.TrimPrefix(rt.Path, "/")
		}
		sb.WriteString(name)
		sb.WriteString(",")
		sb.WriteString(baseURL)
		sb.WriteString(rt.Path)
		sb.WriteString("\n")
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}

func handleTVM3U(w http.ResponseWriter, r *http.Request) {
	defaultServer.mu.RLock()
	var routes []*Route
	for _, rt := range defaultServer.Routes {
		routes = append(routes, rt)
	}
	defaultServer.mu.RUnlock()

	sort.Slice(routes, func(i, j int) bool {
		oi := routes[i].Order
		oj := routes[j].Order
		if oi <= 0 {
			oi = 1 << 30
		}
		if oj <= 0 {
			oj = 1 << 30
		}
		if oi != oj {
			return oi < oj
		}
		return routes[i].Path < routes[j].Path
	})

	baseURL := getBaseURL(r)
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	for _, rt := range routes {
		group := strings.TrimSpace(rt.Group)
		if group == "" {
			group = "默认"
		}
		name := strings.TrimSpace(rt.Name)
		if name == "" {
			name = strings.TrimPrefix(rt.Path, "/")
		}
		attrName := strings.ReplaceAll(name, "\"", "'")
		attrGroup := strings.ReplaceAll(group, "\"", "'")
		attrID := strings.ReplaceAll(rt.Path, "\"", "'")
		sb.WriteString(fmt.Sprintf("#EXTINF:-1 tvg-id=\"%s\" tvg-name=\"%s\" group-title=\"%s\",%s\n", attrID, attrName, attrGroup, name))
		sb.WriteString(baseURL)
		sb.WriteString(rt.Path)
		sb.WriteString("\n")
	}

	w.Header().Set("Content-Type", "application/x-mpegURL; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}

func getBaseURL(r *http.Request) string {
	scheme := ""
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		scheme = strings.TrimSpace(strings.Split(xf, ",")[0])
	}
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}

	host := ""
	if xf := r.Header.Get("X-Forwarded-Host"); xf != "" {
		host = strings.TrimSpace(strings.Split(xf, ",")[0])
	}
	if host == "" {
		host = r.Host
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

const dashboardHTML = `
<!DOCTYPE html>
<html lang="zh-CN">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <title>M3U8 代理管理</title>
    <!-- Bootstrap 5 CSS -->
    <link href="https://cdn.jsdelivr.net/npm/bootstrap@5.3.0/dist/css/bootstrap.min.css" rel="stylesheet">
    <!-- Bootstrap Icons -->
    <link href="https://cdn.jsdelivr.net/npm/bootstrap-icons@1.10.0/font/bootstrap-icons.css" rel="stylesheet">
    <!-- SortableJS -->
    <script src="https://cdn.jsdelivr.net/npm/sortablejs@latest/Sortable.min.js"></script>
    <style>
        body {
            background-color: #f8f9fa;
        }
        .container {
            max-width: 960px;
        }
        .card {
            box-shadow: 0 0.125rem 0.25rem rgba(0, 0, 0, 0.075);
            border: none;
            margin-bottom: 2rem;
        }
        .card-header {
            background-color: #fff;
            border-bottom: 1px solid rgba(0,0,0,.125);
            font-weight: 600;
        }
        .table-hover tbody tr:hover {
            background-color: rgba(0,0,0,.03);
        }
        .action-btn {
            width: 32px;
            height: 32px;
            padding: 0;
            line-height: 32px;
            text-align: center;
        }
        .navbar-brand i {
            margin-right: 8px;
            color: #0d6efd;
        }
        .drag-handle {
            cursor: move;
            color: #adb5bd;
        }
        .sortable-ghost {
            opacity: 0.4;
            background-color: #e9ecef;
        }
    </style>
</head>
<body>
    <nav class="navbar navbar-expand-lg navbar-dark bg-dark mb-4">
        <div class="container">
            <a class="navbar-brand" href="#">
                <i class="bi bi-play-circle-fill"></i>M3U8 代理管理
            </a>
        </div>
    </nav>

    <div class="container">
        <!-- 路由表单 -->
        <div class="card">
            <div class="card-header d-flex justify-content-between align-items-center">
                <span id="formTitle"><i class="bi bi-plus-circle me-2"></i>添加新路由</span>
            </div>
            <div class="card-body">
                <form id="routeForm" onsubmit="event.preventDefault(); saveRoute();">
                    <div class="row g-2 mb-3">
                        <div class="col-12 col-md-5">
                            <label for="group" class="form-label">分组 (可选)</label>
                            <input type="text" class="form-control" id="group" list="groupOptions" placeholder="例如：央视 / 卫视 / 体育">
                            <datalist id="groupOptions"></datalist>
                        </div>
                        <div class="col-12 col-md-7">
                            <label for="name" class="form-label">名称 (可选)</label>
                            <input type="text" class="form-control" id="name" placeholder="例如：CCTV-1 高清">
                        </div>
                    </div>
                    <div class="mb-3">
                        <label for="path" class="form-label">路径</label>
                        <div class="input-group">
                            <span class="input-group-text">/</span>
                            <input type="text" class="form-control" id="path" placeholder="live.m3u8" required>
                        </div>
                        <div class="form-text">访问地址的后缀，例如输入 <code>live.m3u8</code>，访问地址为 <code>/live.m3u8</code></div>
                    </div>
                    <div class="mb-3">
                        <label for="source" class="form-label">源地址</label>
                        <input type="text" class="form-control" id="source" placeholder="http://example.com/stream.m3u8" required>
                        <div class="form-text mt-2">
                            <div class="fw-bold mb-1">支持的源类型：</div>
                            <ul class="mb-0 ps-3">
                                <li><span class="badge bg-primary bg-opacity-10 text-primary border border-primary me-1">网络流</span> <code>http(s)://</code>, <code>rtsp://</code>, <code>rtmp://</code>, <code>rtp://</code>, <code>udp://</code></li>
                                <li><span class="badge bg-success bg-opacity-10 text-success border border-success me-1">本地文件</span> 服务器绝对路径 (如 <code>/data/movie.mp4</code>)</li>
                                <li><span class="badge bg-warning bg-opacity-10 text-warning border border-warning me-1">采集设备</span> Linux 设备 (如 <code>/dev/video0</code>)</li>
                            </ul>
                        </div>
                    </div>
                    <div class="mb-3">
                        <label for="buffer" class="form-label">缓冲秒数</label>
                        <input type="number" class="form-control" id="buffer" value="0" min="0">
                        <div class="form-text">0 表示使用默认值。对于不稳定源可适当增加。</div>
                    </div>
                    <div class="mb-3 form-check">
                        <input type="checkbox" class="form-check-input" id="keepAlive">
                        <label class="form-check-label" for="keepAlive">持续拉流 (Keep Alive)</label>
                        <div class="form-text">开启后将一直保持拉流，即使没有客户端连接。适合需要快速响应的直播源。(注意：开启后会占用服务器资源)</div>
                    </div>
                    <div class="d-flex gap-2">
                        <button type="submit" id="submitBtn" class="btn btn-primary">
                            <i class="bi bi-check-lg me-1"></i>添加路由
                        </button>
                        <button type="button" id="cancelBtn" class="btn btn-secondary" onclick="cancelEdit()" style="display: none;">
                            <i class="bi bi-x-lg me-1"></i>取消修改
                        </button>
                    </div>
                </form>
            </div>
        </div>

        <!-- 路由列表 -->
        <div class="card">
            <div class="card-header d-flex flex-wrap gap-2 justify-content-between align-items-center">
                <div><i class="bi bi-list-ul me-2"></i>当前路由列表</div>
                <div class="d-flex align-items-center gap-2 ms-auto">
                    <button type="button" class="btn btn-sm btn-outline-primary" onclick="openBatchImport()" title="批量导入">
                        <i class="bi bi-upload me-1"></i>批量导入
                    </button>
                    <div class="small text-muted">
                        导出：
                        <a href="/iptv" target="_blank" class="text-decoration-none">/iptv</a> (txt) ，
                        <a href="/tvm3u" target="_blank" class="text-decoration-none">/tvm3u</a> (m3u)
                    </div>
                </div>
            </div>
            <div class="card-body p-0">
                <div class="table-responsive">
                    <table class="table table-hover table-striped mb-0 align-middle" id="routesTable">
                        <thead class="table-light">
                            <tr>
                                <th scope="col" style="width: 5%;"></th>
                                <th scope="col" style="width: 15%;">名称/分组</th>
                                <th scope="col" style="width: 20%;">路径</th>
                                <th scope="col" style="width: 40%;">源地址</th>
                                <th scope="col" style="width: 10%;">缓冲(秒)</th>
                                <th scope="col" style="width: 10%; text-align: right;">操作</th>
                            </tr>
                        </thead>
                        <tbody id="routesBody">
                            <!-- Rows will be populated here -->
                        </tbody>
                    </table>
                </div>
            </div>
        </div>
    </div>

    <div class="modal fade" id="batchImportModal" tabindex="-1" aria-hidden="true">
        <div class="modal-dialog modal-lg modal-dialog-centered">
            <div class="modal-content">
                <div class="modal-header">
                    <h5 class="modal-title">批量导入路由</h5>
                    <button type="button" class="btn-close" data-bs-dismiss="modal" aria-label="Close"></button>
                </div>
                <div class="modal-body">
                    <div class="small text-muted mb-2">每行格式：group,name,path,url,buffer_seconds（buffer_seconds 可选）</div>
                    <textarea class="form-control font-monospace" id="batchImportText" rows="10" placeholder="央视,CCTV-1,/cctv1.m3u8,http://example.com/live.m3u8,0"></textarea>
                    <div id="batchImportResult" class="small mt-2"></div>
                </div>
                <div class="modal-footer">
                    <button type="button" class="btn btn-secondary" data-bs-dismiss="modal">关闭</button>
                    <button type="button" class="btn btn-primary" onclick="submitBatchImport()">
                        <i class="bi bi-check-lg me-1"></i>提交导入
                    </button>
                </div>
            </div>
        </div>
    </div>

    <!-- Bootstrap Bundle with Popper -->
    <script src="https://cdn.jsdelivr.net/npm/bootstrap@5.3.0/dist/js/bootstrap.bundle.min.js"></script>
    <script>
        let allRoutes = [];
        let editingPath = null;
        let editingOrder = null;
        let batchImportModal = null;

        function loadRoutes() {
            fetch('/api/routes')
                .then(res => {
                    if (res.status === 401) {
                        location.reload(); // 触发重新认证
                        return;
                    }
                    return res.json();
                })
                .then(data => {
                    if (!data) return;
                    allRoutes = data;
                    const groupOptions = document.getElementById('groupOptions');
                    if (groupOptions) {
                        const seen = new Set();
                        data.forEach(r => {
                            if (r.group) seen.add(String(r.group).trim());
                        });
                        const groups = Array.from(seen).filter(g => g).sort((a, b) => a.localeCompare(b));
                        groupOptions.innerHTML = groups.map(g => '<option value="' + String(g).replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;').replace(/>/g, '&gt;') + '"></option>').join('');
                    }
                    const tbody = document.querySelector('#routesTable tbody');
                    tbody.innerHTML = '';
                    
                    if (data.length === 0) {
                        tbody.innerHTML = '<tr><td colspan="6" class="text-center py-4 text-muted">暂无路由配置</td></tr>';
                        return;
                    }

                    data.forEach(r => {
                        const tr = document.createElement('tr');
                        tr.dataset.path = r.path; // 用于排序
                        const safePath = r.path.replace(/'/g, "\\'");
                        // 处理路径显示，移除开头的 /
                        const displayPath = r.path.startsWith('/') ? r.path.substring(1) : r.path;
                        
                        tr.innerHTML = ` + "`" + `
                            <td class="align-middle"><i class="bi bi-grip-vertical drag-handle"></i></td>
                            <td>
                                <div class="fw-semibold">${r.name || '-'}</div>
                                ${r.group ? '<div class="small text-muted text-truncate" title="' + r.group + '">' + r.group + '</div>' : ''}
                            </td>
                            <td>
                                <a href="${r.path}" target="_blank" class="text-decoration-none fw-bold">
                                    <i class="bi bi-link-45deg"></i> ${r.path}
                                </a>
                            </td>
                            <td>
                                <div class="text-truncate" style="max-width: 400px;" title="${r.source_url}">
                                    ${r.source_url}
                                </div>
                            </td>
                            <td><span class="badge bg-info text-dark">${r.buffer_seconds}s</span></td>
                            <td class="text-end" style="white-space: nowrap;">
                                <div class="d-inline-flex gap-1 justify-content-end flex-nowrap">
                                    <button class="btn btn-sm btn-outline-success action-btn" onclick="editRoute('${safePath}')" title="修改">
                                        <i class="bi bi-pencil-fill"></i>
                                    </button>
                                    <button class="btn btn-sm btn-outline-danger action-btn" onclick="deleteRoute('${safePath}')" title="删除">
                                        <i class="bi bi-trash-fill"></i>
                                    </button>
                                </div>
                            </td>
                        ` + "`" + `;
                        tbody.appendChild(tr);
                    });
                });
        }

        function editRoute(path) {
            const r = allRoutes.find(x => x.path === path);
            if (!r) return;

            // 如果路径以 / 开头，输入框中去掉它，因为输入框前缀已经有 /
            let inputPath = r.path;
            if (inputPath.startsWith('/')) {
                inputPath = inputPath.substring(1);
            }

            document.getElementById('path').value = inputPath;
            document.getElementById('group').value = r.group || '';
            document.getElementById('name').value = r.name || '';
            document.getElementById('source').value = r.source_url;
            document.getElementById('buffer').value = r.buffer_seconds;
            document.getElementById('keepAlive').checked = r.keep_alive || false;

            editingPath = path;
            editingOrder = r.order || null;
            
            const formTitle = document.getElementById('formTitle');
            formTitle.innerHTML = '<i class="bi bi-pencil-square me-2"></i>修改路由';
            formTitle.className = "text-primary";
            
            const submitBtn = document.getElementById('submitBtn');
            submitBtn.innerHTML = '<i class="bi bi-save me-1"></i>保存修改';
            submitBtn.className = "btn btn-success";
            
            document.getElementById('cancelBtn').style.display = 'inline-block';
            window.scrollTo({ top: 0, behavior: 'smooth' });
        }

        function cancelEdit() {
            document.getElementById('group').value = '';
            document.getElementById('name').value = '';
            document.getElementById('path').value = '';
            document.getElementById('source').value = '';
            document.getElementById('buffer').value = '0';

            editingPath = null;
            editingOrder = null;
            
            const formTitle = document.getElementById('formTitle');
            formTitle.innerHTML = '<i class="bi bi-plus-circle me-2"></i>添加新路由';
            formTitle.className = "";

            const submitBtn = document.getElementById('submitBtn');
            submitBtn.innerHTML = '<i class="bi bi-check-lg me-1"></i>添加路由';
            submitBtn.className = "btn btn-primary";

            document.getElementById('cancelBtn').style.display = 'none';
        }

        function saveRoute() {
            const group = document.getElementById('group').value.trim();
            const name = document.getElementById('name').value.trim();
            let pathInput = document.getElementById('path').value.trim();
            const source = document.getElementById('source').value.trim();
            const buffer = parseInt(document.getElementById('buffer').value);
            const keepAlive = document.getElementById('keepAlive').checked;

            if (!pathInput || !source) {
                alert('路径和源地址不能为空');
                return;
            }

            // 自动补全前缀 /
            if (!pathInput.startsWith('/')) {
                pathInput = '/' + pathInput;
            }

            const doSave = () => {
                let orderToSend = 0;
                if (editingPath) {
                    const old = allRoutes.find(x => x.path === editingPath);
                    if (old && old.order) orderToSend = old.order;
                }
                if (!orderToSend && editingOrder) orderToSend = editingOrder;
                fetch('/api/routes', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        group: group,
                        name: name,
                        path: pathInput,
                        source_url: source,
                        buffer_seconds: buffer,
                        order: orderToSend,
                        keep_alive: keepAlive
                    })
                }).then(res => {
                    if (res.ok) {
                        cancelEdit();
                        loadRoutes();
                    } else {
                        res.text().then(alert);
                    }
                });
            };

            if (editingPath && editingPath !== pathInput) {
                if (!confirm('路径已更改，将删除旧路由并创建新路由，确定吗？')) return;
                fetch('/api/routes?path=' + encodeURIComponent(editingPath), { method: 'DELETE' })
                    .then(res => {
                        if (res.ok) doSave();
                        else res.text().then(alert);
                    });
            } else {
                doSave();
            }
        }

        function deleteRoute(path) {
            if (!confirm('确定要删除 ' + path + ' 吗?')) return;
            fetch('/api/routes?path=' + encodeURIComponent(path), {
                method: 'DELETE'
            }).then(res => {
                if (res.ok) loadRoutes();
                else res.text().then(alert);
            });
        }

        function openBatchImport() {
            const el = document.getElementById('batchImportModal');
            batchImportModal = batchImportModal || new bootstrap.Modal(el);
            document.getElementById('batchImportText').value = '';
            document.getElementById('batchImportResult').innerHTML = '';
            batchImportModal.show();
        }

        function submitBatchImport() {
            const text = document.getElementById('batchImportText').value || '';
            const resultEl = document.getElementById('batchImportResult');
            resultEl.className = 'small mt-2 text-muted';
            resultEl.textContent = '导入中...';

            fetch('/api/routes/import', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ text })
            }).then(async res => {
                if (!res.ok) {
                    const t = await res.text();
                    throw new Error(t || '导入失败');
                }
                return res.json();
            }).then(data => {
                const added = data.added || 0;
                const updated = data.updated || 0;
                const failed = data.failed || 0;
                const errors = data.errors || [];
                let html = '已处理：新增 ' + added + '，更新 ' + updated + '，失败 ' + failed;
                if (errors.length > 0) {
                    html += '<div class="mt-2 text-danger"><div class="fw-semibold">错误明细：</div><div class="font-monospace" style="white-space: pre-wrap;">' + errors.join('\n') + '</div></div>';
                } else {
                    html += '<div class="mt-2 text-success">导入成功</div>';
                }
                resultEl.className = 'small mt-2';
                resultEl.innerHTML = html;
                loadRoutes();
            }).catch(err => {
                resultEl.className = 'small mt-2 text-danger';
                resultEl.textContent = String(err && err.message ? err.message : err);
            });
        }

        loadRoutes();

        // 初始化 SortableJS
        new Sortable(document.getElementById('routesBody'), {
            animation: 150,
            handle: '.drag-handle',
            ghostClass: 'sortable-ghost',
            onEnd: function (evt) {
                const rows = document.querySelectorAll('#routesBody tr');
                const paths = Array.from(rows).map(row => row.dataset.path).filter(p => p);
                
                if (paths.length > 0) {
                    fetch('/api/routes/reorder', {
                        method: 'POST',
                        headers: { 'Content-Type': 'application/json' },
                        body: JSON.stringify(paths)
                    }).then(res => {
                        if (!res.ok) {
                            console.error('Reorder failed');
                            loadRoutes(); // 恢复原状
                        }
                    });
                }
            }
        });
    </script>
</body>
</html>
`
