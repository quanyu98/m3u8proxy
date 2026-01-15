package proxy

import (
	"encoding/json"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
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
	Path          string `json:"path"`
	SourceURL     string `json:"source_url"`
	BufferSeconds int    `json:"buffer_seconds"`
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
		AddProxy(rc.Path, rc.SourceURL, rc.BufferSeconds)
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
			Path:          r.Path,
			SourceURL:     r.SourceURL,
			BufferSeconds: r.BufferSeconds,
		})
	}
	defaultServer.mu.RUnlock()

	// 排序以保证文件内容稳定
	sort.Slice(routes, func(i, j int) bool {
		return routes[i].Path < routes[j].Path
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
				Path:          r.Path,
				SourceURL:     r.SourceURL,
				BufferSeconds: r.BufferSeconds,
			})
		}
		defaultServer.mu.RUnlock()

		sort.Slice(routes, func(i, j int) bool {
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

		AddProxy(rc.Path, rc.SourceURL, rc.BufferSeconds)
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
            <div class="card-header">
                <i class="bi bi-list-ul me-2"></i>当前路由列表
            </div>
            <div class="card-body p-0">
                <div class="table-responsive">
                    <table class="table table-hover table-striped mb-0 align-middle" id="routesTable">
                        <thead class="table-light">
                            <tr>
                                <th scope="col" style="width: 25%;">路径</th>
                                <th scope="col" style="width: 50%;">源地址</th>
                                <th scope="col" style="width: 10%;">缓冲(秒)</th>
                                <th scope="col" style="width: 15%; text-align: right;">操作</th>
                            </tr>
                        </thead>
                        <tbody>
                            <!-- Rows will be populated here -->
                        </tbody>
                    </table>
                </div>
            </div>
        </div>
    </div>

    <!-- Bootstrap Bundle with Popper -->
    <script src="https://cdn.jsdelivr.net/npm/bootstrap@5.3.0/dist/js/bootstrap.bundle.min.js"></script>
    <script>
        let allRoutes = [];
        let editingPath = null;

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
                    const tbody = document.querySelector('#routesTable tbody');
                    tbody.innerHTML = '';
                    
                    if (data.length === 0) {
                        tbody.innerHTML = '<tr><td colspan="4" class="text-center py-4 text-muted">暂无路由配置</td></tr>';
                        return;
                    }

                    data.forEach(r => {
                        const tr = document.createElement('tr');
                        const safePath = r.path.replace(/'/g, "\\'");
                        // 处理路径显示，移除开头的 /
                        const displayPath = r.path.startsWith('/') ? r.path.substring(1) : r.path;
                        
                        tr.innerHTML = ` + "`" + `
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
                            <td class="text-end">
                                <button class="btn btn-sm btn-outline-success action-btn me-1" onclick="editRoute('${safePath}')" title="修改">
                                    <i class="bi bi-pencil-fill"></i>
                                </button>
                                <button class="btn btn-sm btn-outline-danger action-btn" onclick="deleteRoute('${safePath}')" title="删除">
                                    <i class="bi bi-trash-fill"></i>
                                </button>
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
            document.getElementById('source').value = r.source_url;
            document.getElementById('buffer').value = r.buffer_seconds;

            editingPath = path;
            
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
            document.getElementById('path').value = '';
            document.getElementById('source').value = '';
            document.getElementById('buffer').value = '0';

            editingPath = null;
            
            const formTitle = document.getElementById('formTitle');
            formTitle.innerHTML = '<i class="bi bi-plus-circle me-2"></i>添加新路由';
            formTitle.className = "";

            const submitBtn = document.getElementById('submitBtn');
            submitBtn.innerHTML = '<i class="bi bi-check-lg me-1"></i>添加路由';
            submitBtn.className = "btn btn-primary";

            document.getElementById('cancelBtn').style.display = 'none';
        }

        function saveRoute() {
            let pathInput = document.getElementById('path').value.trim();
            const source = document.getElementById('source').value.trim();
            const buffer = parseInt(document.getElementById('buffer').value);

            if (!pathInput || !source) {
                alert('路径和源地址不能为空');
                return;
            }

            // 自动补全前缀 /
            if (!pathInput.startsWith('/')) {
                pathInput = '/' + pathInput;
            }

            const doSave = () => {
                fetch('/api/routes', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ path: pathInput, source_url: source, buffer_seconds: buffer })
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

        loadRoutes();
    </script>
</body>
</html>
`
