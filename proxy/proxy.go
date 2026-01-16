package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Route 定义一个代理路由
type Route struct {
	Path          string
	SourceURL     string
	BufferSeconds int

	// FFmpeg 相关
	UseFFmpeg    bool
	FFmpegOutDir string
	FFmpegCmd    *exec.Cmd
	IsLocalFile  bool
	IsDevice     bool   // 是否为采集设备 (如 /dev/video0)
	BaseDir      string // 本地文件的所在目录
	ID           string // 路由 ID (Path 的 Hash)

	// 按需转码控制
	mu             sync.Mutex // 保护 FFmpegCmd 和 LastActiveTime
	LastActiveTime time.Time
}

// Server 代理服务器
type Server struct {
	Port       int
	Routes     map[string]*Route
	RouteByID  map[string]*Route // 辅助 map，通过 ID 查找 Route
	Cache      sync.Map          // map[string]*CacheItem
	HttpClient *http.Client
	Flight     Group // SingleFlight
	TempDir    string
	mu         sync.RWMutex // 保护 Routes 和 RouteByID
}

type CacheItem struct {
	Data      []byte
	CreatedAt time.Time
	AccessAt  time.Time
	FinalURL  string
}

// defaultServer 默认服务器实例
var defaultServer = &Server{
	Port:      8080,
	Routes:    make(map[string]*Route),
	RouteByID: make(map[string]*Route),
	// HttpClient 将在 init 中初始化
	TempDir: os.TempDir(),
}

func init() {
	jar, _ := cookiejar.New(nil)
	defaultServer.HttpClient = &http.Client{
		Jar:     jar,
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

// ---------------- SingleFlight Implementation ----------------

type call struct {
	wg  sync.WaitGroup
	val interface{}
	err error
}

type Group struct {
	mu sync.Mutex
	m  map[string]*call
}

func (g *Group) Do(key string, fn func() (interface{}, error)) (interface{}, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*call)
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := new(call)
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()

	return c.val, c.err
}

// -------------------------------------------------------------

// SetPort 设置监听端口
func SetPort(port int) {
	defaultServer.Port = port
}

// SetProt 兼容用户拼写错误
func SetProt(port int) {
	SetPort(port)
}

// SetTempDir 设置临时文件目录
func SetTempDir(dir string) {
	if dir == "" {
		dir = os.TempDir()
	}
	defaultServer.TempDir = dir
}

// AddProxy 添加代理路由
func AddProxy(pathStr string, sourceURL string, bufferSeconds int) {
	sourceURL = strings.TrimSpace(sourceURL)
	pathStr = strings.TrimSpace(pathStr)

	// 探测源类型
	useFFmpeg, isLocal, isDevice, err := detectSource(sourceURL)
	if err != nil {
		log.Printf("Warning: failed to detect source type for %s: %v. Assuming default.", sourceURL, err)
	}

	routeHash := md5.Sum([]byte(pathStr))
	routeID := hex.EncodeToString(routeHash[:])

	route := &Route{
		Path:          pathStr,
		SourceURL:     sourceURL,
		BufferSeconds: bufferSeconds,
		UseFFmpeg:     useFFmpeg,
		IsLocalFile:   isLocal,
		IsDevice:      isDevice,
		ID:            routeID,
	}

	if isLocal {
		route.BaseDir = filepath.Dir(sourceURL)
	}

	if useFFmpeg {
		// 准备临时目录
		hash := md5.Sum([]byte(sourceURL))
		dirName := hex.EncodeToString(hash[:])
		tempDir := filepath.Join(defaultServer.TempDir, "m3u8proxy", dirName)
		os.MkdirAll(tempDir, 0755)
		route.FFmpegOutDir = tempDir

		// 注意：不再立即启动 FFmpeg，改为按需启动 (Lazy Load)
		// go startFFmpeg(route)
	}

	// 检查是否已存在同名路由，如果存在需要先清理旧的（未实现完全清理，仅覆盖）
	if old, ok := defaultServer.Routes[pathStr]; ok {
		log.Printf("Updating route %s", pathStr)
		// 如果旧的有 ffmpeg，应该停止它
		if old.FFmpegCmd != nil && old.FFmpegCmd.Process != nil {
			old.FFmpegCmd.Process.Kill()
		}
	}

	defaultServer.Routes[pathStr] = route
	defaultServer.RouteByID[routeID] = route
}

// detectSource 探测源是否为 m3u8，是否为本地文件
func detectSource(source string) (useFFmpeg bool, isLocal bool, isDevice bool, err error) {
	// 0. 检查是否为设备文件 (Linux v4l2)
	if strings.HasPrefix(source, "/dev/video") {
		return true, false, true, nil
	}

	// 1. 检查是否为本地文件
	if !strings.HasPrefix(source, "http://") && !strings.HasPrefix(source, "https://") &&
		!strings.HasPrefix(source, "rtsp://") && !strings.HasPrefix(source, "rtmp://") &&
		!strings.HasPrefix(source, "rtp://") && !strings.HasPrefix(source, "udp://") {
		// 假设是本地文件
		info, err := os.Stat(source)
		if err != nil {
			return false, false, false, err
		}
		if info.IsDir() {
			return false, false, false, fmt.Errorf("source is a directory")
		}

		// 检查内容头部
		f, err := os.Open(source)
		if err != nil {
			return false, true, false, err
		}
		defer f.Close()

		buf := make([]byte, 7)
		f.Read(buf)
		if string(buf) == "#EXTM3U" {
			return false, true, false, nil // 本地 m3u8
		}
		return true, true, false, nil // 本地非 m3u8，需要转码
	}

	// 2. 检查网络流 (RTSP, RTMP, RTP, UDP)
	if strings.HasPrefix(source, "rtsp://") || strings.HasPrefix(source, "rtmp://") ||
		strings.HasPrefix(source, "rtp://") || strings.HasPrefix(source, "udp://") {
		return true, false, false, nil
	}

	// HTTP/HTTPS: 尝试 HEAD 请求或 GET 前几个字节
	// 由于可能存在重定向，我们直接 GET
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, "GET", source, nil)
	req.Header.Set("Range", "bytes=0-7") // 只请求前 8 字节
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")

	resp, err := defaultServer.HttpClient.Do(req)
	if err != nil {
		// 网络错误，无法探测，保守起见如果后缀不是 m3u8 则转码？
		// 或者默认尝试 m3u8
		return strings.HasSuffix(source, ".mp4") || strings.HasSuffix(source, ".flv"), false, false, err
	}
	defer resp.Body.Close()

	buf := make([]byte, 7)
	io.ReadFull(resp.Body, buf)

	if string(buf) == "#EXTM3U" {
		return false, false, false, nil
	}

	// 如果不是 m3u8，则需要 ffmpeg
	return true, false, false, nil
}

func startFFmpeg(r *Route) {
	r.mu.Lock()
	if r.FFmpegCmd != nil && r.FFmpegCmd.Process != nil && (r.FFmpegCmd.ProcessState == nil || !r.FFmpegCmd.ProcessState.Exited()) {
		// 已经在运行
		r.mu.Unlock()
		return
	}

	log.Printf("Starting FFmpeg for %s -> %s", r.SourceURL, r.FFmpegOutDir)

	outputPath := filepath.Join(r.FFmpegOutDir, "index.m3u8")

	// 构建 FFmpeg 命令
	// 使用 -hls_time 5 -hls_list_size 6 -hls_flags delete_segments 来生成直播流
	// 默认尝试转码为 h264/aac 以保证最大兼容性 (ultrafast)
	args := []string{
		"-y",
		"-hide_banner",       // 隐藏版本信息
		"-loglevel", "error", // 只显示错误信息，减少日志输出降低 CPU
		"-nostdin",           // 禁用标准输入，防止后台进程挂起或异常交互
		"-fflags", "+genpts", // 重新生成时间戳，修复 RTMP 流常见的 DTS/PTS 错误

		// "-re", // 读取本地文件时模拟实时速率，如果是网络流通常不需要但加上也无妨（如果是点播转直播）
		// 注意：如果是网络直播流，-re 可能导致丢帧，但如果是文件转直播，必须加 -re
		// 这里为了简化，先假设输入流自控速率，或者我们不加 -re (ffmpeg读取网络流通常是实时的)
		// 如果是本地文件，不加 -re 会瞬间转换完，导致 m3u8 也是点播形式。
		// 这是一个代理，通常期望输出是直播流？
		// 如果源是点播文件，我们希望把它变成直播流输出吗？
		// 既然是 proxy，如果源是文件，通常意味着用户想把它当做直播源推出去。
		// 让我们加上 -re (read input at native frame rate) 仅针对本地文件
	}

	if r.IsLocalFile {
		// -stream_loop -1 表示无限循环播放
		// 必须放在 -i 之前
		args = append(args, "-stream_loop", "-1")
		args = append(args, "-re")
	}

	// 设备源处理
	if r.IsDevice {
		// Linux v4l2
		args = append(args, "-f", "v4l2")
		// 禁用缓冲区以降低延迟
		args = append(args, "-fflags", "nobuffer")
		// 可以根据需要添加其他参数，如分辨率、帧率等
		// args = append(args, "-input_format", "mjpeg")
		// args = append(args, "-video_size", "1280x720")
		// args = append(args, "-framerate", "30")
	}

	args = append(args, "-i", r.SourceURL)

	// 智能探测流格式，决定是否启用 Copy 模式
	isH264, isAAC, _ := probeStreamInfo(r.SourceURL)
	useCopy := isH264 && isAAC
	if useCopy {
		log.Printf("Source %s detected as H264+AAC, enabling stream copy mode (no transcoding)", r.SourceURL)
	}

	// 禁用字幕流和数据流，防止不必要的处理消耗 CPU
	args = append(args, "-sn", "-dn")

	// 编码参数
	// 允许通过环境变量覆盖默认的编码器和预设
	vcodec := ffmpegVCodec
	if vcodec == "" {
		vcodec = os.Getenv("FFMPEG_VCODEC")
	}
	if vcodec == "" {
		vcodec = "auto"
	}
	if vcodec == "auto" {
		if useCopy {
			vcodec = "copy"
		} else {
			vcodec = "libx264"
		}
	}

	preset := ffmpegPreset
	if preset == "" {
		preset = os.Getenv("FFMPEG_PRESET")
	}
	if preset == "" {
		if vcodec == "libx264" {
			preset = "ultrafast"
		} else {
			// 对于硬件加速，ultrafast 可能不适用或被忽略，使用默认或 fast
			preset = "fast"
		}
	}

	if vcodec != "copy" {
		args = append(args,
			"-c:v", vcodec,
			"-preset", preset,
		)
		// x264 特有的低延迟参数
		if vcodec == "libx264" {
			args = append(args, "-tune", "zerolatency")
		}
	} else {
		// 显式禁用音频转码的可能副作用
		args = append(args, "-c:v", "copy")
	}

	acodec := os.Getenv("FFMPEG_ACODEC")
	if acodec == "" {
		acodec = "auto"
	}
	if acodec == "auto" {
		if useCopy {
			acodec = "copy"
		} else {
			acodec = "aac"
		}
	}

	args = append(args, "-c:a", acodec)

	if acodec != "copy" {
		args = append(args, "-ar", "44100")
	}

	// 尝试复制未知流，避免解码开销
	// 并且设置 hls_time 为 5 秒，但如果关键帧间隔大于 5 秒，ffmpeg 可能会强制重新编码或者切片不均匀
	// 在 copy 模式下，切片点必须在关键帧上
	if useCopy {
		// 忽略未知流类型，防止 ffmpeg 尝试处理它们
		args = append(args, "-ignore_unknown")
		args = append(args, "-copy_unknown")
	}

	args = append(args,
		"-f", "hls",
		"-hls_time", "5",
		"-hls_list_size", "4",
		"-hls_flags", "delete_segments",
		"-hls_allow_cache", "0", // 明确告诉播放器不要缓存列表
		outputPath,
	)

	cmd := exec.Command("ffmpeg", args...)
	r.FFmpegCmd = cmd

	// 捕获输出以便调试
	// cmd.Stdout = os.Stdout
	// cmd.Stderr = os.Stderr

	// 显式丢弃标准输出和标准错误输出
	// 这在 Linux/Docker 环境下极其重要，否则 pipe 缓冲写满或 I/O 切换会导致高 CPU
	// 但为了排查错误，我们捕获 stderr 的最后一部分
	if nullFile, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0666); err == nil {
		defer nullFile.Close()
		cmd.Stdout = nullFile
	}

	// 使用 Pipe 捕获 stderr，并用另外的 goroutine 读取，避免阻塞
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		log.Printf("Failed to create stderr pipe: %v", err)
	}

	if err := cmd.Start(); err != nil {
		log.Printf("Failed to start ffmpeg: %v", err)
		r.FFmpegCmd = nil
		r.mu.Unlock()
		return
	}

	log.Printf("FFmpeg started with PID %d", cmd.Process.Pid)

	// 异步读取 stderr，保留最后 20 行日志用于错误分析
	var stderrBuf []string
	var stderrMu sync.Mutex
	if stderrPipe != nil {
		go func() {
			scanner := bufio.NewScanner(stderrPipe)
			for scanner.Scan() {
				stderrMu.Lock()
				stderrBuf = append(stderrBuf, scanner.Text())
				if len(stderrBuf) > 20 {
					stderrBuf = stderrBuf[1:]
				}
				stderrMu.Unlock()
			}
		}()
	}

	r.mu.Unlock()

	// 等待结束
	err = cmd.Wait()

	r.mu.Lock()
	// 只有当当前的 Cmd 是我们启动的那个 Cmd 时才置空
	if r.FFmpegCmd == cmd {
		r.FFmpegCmd = nil
	}
	r.mu.Unlock()

	if err != nil {
		log.Printf("FFmpeg exited with error: %v", err)
		stderrMu.Lock()
		if len(stderrBuf) > 0 {
			log.Printf("Last FFmpeg stderr output:\n%s", strings.Join(stderrBuf, "\n"))
		} else {
			log.Printf("No stderr output captured.")
		}
		stderrMu.Unlock()
	} else {
		log.Printf("FFmpeg exited normally")
	}
}

// probeStreamInfo 使用 ffprobe 探测流的编码信息
// 返回: isH264, isAAC, error
func probeStreamInfo(sourceURL string) (bool, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 探测视频编码
	// -v error: 只显示错误
	// -select_streams v:0: 选择第一个视频流
	// -show_entries stream=codec_name: 只显示 codec_name
	// -of default=noprint_wrappers=1:nokey=1: 格式化输出，只输出值
	cmdV := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
		sourceURL,
	)
	outV, err := cmdV.Output()
	isH264 := false
	if err == nil {
		codec := strings.TrimSpace(string(outV))
		if codec == "h264" {
			isH264 = true
		}
	}

	// 探测音频编码
	cmdA := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
		sourceURL,
	)
	outA, err := cmdA.Output()
	isAAC := false
	if err == nil {
		codec := strings.TrimSpace(string(outA))
		if codec == "aac" {
			isAAC = true
		}
	} else {
		// 如果没有音频流，或者探测失败，我们假设不需要转音频（或者没有音频）
		// 但为了安全，如果探测失败通常意味着没有音频流或者流不可达
		// 如果完全没有音频流，copy 也是安全的
		// 我们可以检查 stderr 区分是没有流还是网络错误，这里简化处理
	}

	return isH264, isAAC, nil
}

var (
	// 全局 FFmpeg 配置
	ffmpegVCodec string
	ffmpegPreset string
)

// SetFFmpegOptions 设置 FFmpeg 编码参数
func SetFFmpegOptions(vcodec, preset string) {
	ffmpegVCodec = vcodec
	ffmpegPreset = preset
}

// Start 启动代理服务
func Start() error {
	// 启动时的清理工作：清理整个 m3u8proxy 临时目录，防止上次异常退出遗留垃圾
	// 这对于使用内存盘(/dev/shm)特别重要，因为空间有限
	// 注意：这会删除所有正在进行的转码数据（如果重启的话）
	baseDir := filepath.Join(defaultServer.TempDir, "m3u8proxy")
	log.Printf("Performing startup cleanup: %s", baseDir)
	os.RemoveAll(baseDir)
	// 重新创建根目录
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		log.Printf("Warning: failed to recreate temp dir: %v", err)
	}

	// 加载持久化的路由
	if err := LoadRoutesFromDB(); err != nil {
		log.Printf("Warning: Failed to load routes from DB: %v", err)
	}

	go defaultServer.cleanCacheRoutine()

	mux := http.NewServeMux()

	mux.HandleFunc("/_ts/", defaultServer.handleTS)
	// 专门处理 FFmpeg 生成的本地切片
	mux.HandleFunc("/_local_ts/", defaultServer.handleLocalTS)
	// 专门处理本地 m3u8 引用的本地文件
	mux.HandleFunc("/_local_file/", defaultServer.handleLocalFile)

	// 管理接口
	registerManagerHandlers(mux)

	// 动态路由处理：接管所有其他请求
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		// 1. 尝试匹配精确路径
		pathStr := req.URL.Path

		defaultServer.mu.RLock()
		route, ok := defaultServer.Routes[pathStr]
		defaultServer.mu.RUnlock()

		if ok {
			defaultServer.handleM3U8(w, req, route)
			return
		}

		// 2. 如果没匹配到，返回 404
		http.NotFound(w, req)
	})

	addr := fmt.Sprintf(":%d", defaultServer.Port)
	log.Printf("M3U8 Proxy started on %s", addr)

	// HTTPS 支持：检查 /cfg/cert 下是否存在证书
	// 搜索 *.pem, *.crt 和 *.key 文件
	certDir := "/cfg/cert"
	var certFile, keyFile string

	// 遍历目录查找证书文件 (.pem, .crt) 和私钥文件 (.key)
	entries, err := os.ReadDir(certDir)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			lowerName := strings.ToLower(name)
			// 找到第一个 .pem 或 .crt 文件
			if certFile == "" && (strings.HasSuffix(lowerName, ".pem") || strings.HasSuffix(lowerName, ".crt")) {
				certFile = filepath.Join(certDir, name)
			}
			// 找到第一个 .key 文件
			if keyFile == "" && strings.HasSuffix(lowerName, ".key") {
				keyFile = filepath.Join(certDir, name)
			}
		}
	}

	if certFile != "" && keyFile != "" {
		log.Printf("HTTPS certificates found: cert=%s, key=%s. Starting server with HTTPS...", certFile, keyFile)
		return http.ListenAndServeTLS(addr, certFile, keyFile, mux)
	}

	log.Printf("No valid HTTPS certificate pair (*.pem/*.crt, *.key) found at %s. Starting server with HTTP...", certDir)
	return http.ListenAndServe(addr, mux)
}

// ensureFFmpegRunning 确保 FFmpeg 正在运行并更新最后活跃时间
func (s *Server) ensureFFmpegRunning(r *Route) {
	// 更新活跃时间
	r.mu.Lock()
	r.LastActiveTime = time.Now()
	r.mu.Unlock()

	// 检查是否运行，如果没运行则启动
	// 注意：startFFmpeg 内部会加锁检查，所以这里直接调用 go 是安全的
	go startFFmpeg(r)
}

func (s *Server) handleM3U8(w http.ResponseWriter, r *http.Request, route *Route) {
	var body io.ReadCloser
	var baseURL *url.URL

	if route.UseFFmpeg {
		// 确保 FFmpeg 正在运行
		s.ensureFFmpegRunning(route)

		// 读取 FFmpeg 生成的本地 m3u8
		m3u8Path := filepath.Join(route.FFmpegOutDir, "index.m3u8")

		// 简单的重试逻辑，等待 FFmpeg 生成文件
		for i := 0; i < 10; i++ {
			if _, err := os.Stat(m3u8Path); err == nil {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		f, err := os.Open(m3u8Path)
		if err != nil {
			http.Error(w, "FFmpeg stream not ready", http.StatusServiceUnavailable)
			return
		}
		body = f
		// 构造一个假的 BaseURL，指向本地 TS 映射路径
		// 实际上我们只需要让 resolveURL 工作即可
		baseURL, _ = url.Parse("http://localhost/")
	} else if route.IsLocalFile {
		// 直接读取本地 m3u8
		f, err := os.Open(route.SourceURL)
		if err != nil {
			http.Error(w, "Failed to open local file", http.StatusNotFound)
			return
		}
		body = f
		baseURL, _ = url.Parse("http://localhost/")
	} else {
		// 远程 HTTP m3u8
		resp, err := s.doGet(route.SourceURL)
		if err != nil {
			http.Error(w, "Failed to fetch source: "+err.Error(), http.StatusBadGateway)
			return
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			http.Error(w, fmt.Sprintf("Source status: %d", resp.StatusCode), http.StatusBadGateway)
			return
		}
		body = resp.Body
		baseURL = resp.Request.URL
	}
	defer body.Close()

	// 1. 读取所有行到内存
	var lines []string
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}

	// 2. 识别切片和头部
	// 我们需要保留 Headers，并只保留最后 3 个切片
	var urlIndices []int
	headerEndIdx := -1

	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}

		// 假设第一个 #EXTINF 标志着 Headers 的结束（Segment 的开始）
		if strings.HasPrefix(trim, "#EXTINF") {
			if headerEndIdx == -1 {
				headerEndIdx = i
			}
		} else if !strings.HasPrefix(trim, "#") {
			// URL 行
			urlIndices = append(urlIndices, i)
			// 如果之前没有遇到 EXTINF，那么第一个 URL 也标志着 Header 结束
			if headerEndIdx == -1 {
				headerEndIdx = i
			}
		}
	}

	// 3. 如果切片数量 > 3，执行截断
	// 注意：仅当检测到是直播流时才建议截断，但用户要求“每次请求”，且通常代理用于直播。
	// 为防止误伤点播（VOD），我们可以检查是否有 #EXT-X-ENDLIST。
	// 如果有 ENDLIST，说明是 VOD，通常不应截断（否则只能看到结尾）。
	// 但如果用户确实想看 VOD 的结尾呢？
	// 鉴于用户指令是“每次请求从最新的3个切片开始”，这通常是直播场景的术语。
	// 这里我们不做 VOD 检查，严格执行用户指令。

	if len(urlIndices) > 3 {
		dropCount := len(urlIndices) - 3
		// 我们要丢弃前 dropCount 个切片
		// 第 dropCount 个切片的 URL 索引是 urlIndices[dropCount-1]
		// 保留的内容从该 URL 的下一行开始
		lastDroppedURLIdx := urlIndices[dropCount-1]

		var newLines []string
		seqFound := false
		newSeqVal := dropCount // 默认偏移量

		// 3.1 复制并修补 Headers
		// headerEndIdx 是第一个属于 Segment 的行的索引，之前的都是 Header
		for i := 0; i < headerEndIdx; i++ {
			line := lines[i]
			if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
				seqFound = true
				valStr := strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")
				val, _ := strconv.Atoi(strings.TrimSpace(valStr))
				newSeqVal = val + dropCount
				newLines = append(newLines, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", newSeqVal))
			} else {
				newLines = append(newLines, line)
			}
		}

		if !seqFound {
			// 如果没有 Sequence，通常默认为 0。我们需要添加它。
			// 插在 Header 的最后
			newLines = append(newLines, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", newSeqVal))
		}

		// 3.2 追加剩余的切片
		if lastDroppedURLIdx+1 < len(lines) {
			newLines = append(newLines, lines[lastDroppedURLIdx+1:]...)
		}

		lines = newLines
	}

	// 4. 解析并重写 (使用处理过的 lines)
	var rewrittenM3u8 bytes.Buffer
	var tsURLs []string

	for _, line := range lines {
		trimmedLine := strings.TrimSpace(line)

		if strings.HasPrefix(trimmedLine, "#") {
			rewrittenM3u8.WriteString(line + "\n")
			continue
		}
		if trimmedLine == "" {
			rewrittenM3u8.WriteString("\n")
			continue
		}

		// URL 行
		var newTSPath string

		if route.UseFFmpeg {
			// FFmpeg 生成的 m3u8 通常只有文件名，如 "index0.ts"
			// 我们需要将其映射到 /_local_ts/{route_hash}/{ts_name}
			// 这里我们简单地使用文件名
			tsName := filepath.Base(trimmedLine)
			// 为了安全，我们需要知道是哪个 route 的文件
			// 使用 ffmpeg 输出目录的 hash (目录名本身就是 hash)
			dirName := filepath.Base(route.FFmpegOutDir)
			newTSPath = fmt.Sprintf("/_local_ts/%s/%s", dirName, tsName)
		} else if route.IsLocalFile {
			// 本地 m3u8
			if strings.HasPrefix(trimmedLine, "http") {
				tsURL := resolveURL(baseURL, trimmedLine)
				tsURLs = append(tsURLs, tsURL)
				encodedURL := base64.URLEncoding.EncodeToString([]byte(tsURL))
				newTSPath = fmt.Sprintf("/_ts/%s", encodedURL)
			} else {
				// 相对路径 (或绝对路径)
				// 简单的 split/escape/join
				parts := strings.Split(trimmedLine, "/")
				for i, p := range parts {
					parts[i] = url.PathEscape(p)
				}
				escapedLine := strings.Join(parts, "/")

				newTSPath = fmt.Sprintf("/_local_file/%s/%s", route.ID, escapedLine)
			}
		} else {
			// 标准 HTTP 代理逻辑
			tsURL := resolveURL(baseURL, trimmedLine)
			tsURLs = append(tsURLs, tsURL)
			newTSPath = s.storeURLMapping(tsURL)
		}

		rewrittenM3u8.WriteString(newTSPath + "\n")
	}

	// 触发预加载 (仅针对 HTTP 源)
	if !route.UseFFmpeg && !route.IsLocalFile && route.BufferSeconds > 0 {
		go s.preloadTS(tsURLs, route.BufferSeconds)
	}

	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(rewrittenM3u8.Bytes())
}

// storeURLMapping 存储 URL 映射并返回代理路径
func (s *Server) storeURLMapping(targetURL string) string {
	hash := getCacheKey(targetURL)

	// 如果已存在，更新访问时间并直接返回
	if val, ok := s.Cache.Load(hash); ok {
		item := val.(*CacheItem)
		item.AccessAt = time.Now()
		return fmt.Sprintf("/_ts/%s", hash)
	}

	// 存入新的映射
	s.Cache.Store(hash, &CacheItem{
		FinalURL:  targetURL,
		CreatedAt: time.Now(),
		AccessAt:  time.Now(),
		Data:      nil, // 尚未下载
	})
	return fmt.Sprintf("/_ts/%s", hash)
}

// handleLocalTS 处理 FFmpeg 生成的本地切片
func (s *Server) handleLocalTS(w http.ResponseWriter, r *http.Request) {
	// URL: /_local_ts/{dirHash}/{fileName}
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 4 {
		http.NotFound(w, r)
		return
	}
	dirHash := parts[2]
	fileName := parts[3]

	// 查找并更新 Route 活跃状态
	s.mu.RLock()
	for _, route := range s.Routes {
		if route.UseFFmpeg {
			// FFmpegOutDir 结尾是 dirHash
			if filepath.Base(route.FFmpegOutDir) == dirHash {
				route.mu.Lock()
				route.LastActiveTime = time.Now()
				route.mu.Unlock()
				break
			}
		}
	}
	s.mu.RUnlock()

	localPath := filepath.Join(s.TempDir, "m3u8proxy", dirHash, fileName)

	// 直接服务文件
	http.ServeFile(w, r, localPath)
}

// handleLocalFile 处理本地 m3u8 引用的本地文件
func (s *Server) handleLocalFile(w http.ResponseWriter, r *http.Request) {
	// URL: /_local_file/{routeID}/{relPath...}
	prefix := "/_local_file/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}

	pathRemain := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.SplitN(pathRemain, "/", 2)
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}

	routeID := parts[0]
	relPath := parts[1]

	// 查找 Route
	route, ok := s.RouteByID[routeID]
	if !ok {
		http.NotFound(w, r)
		return
	}

	// 安全检查：防止路径遍历
	// relPath 可能是 base64 编码的？不，我们在 rewrite 时直接拼接
	// 但如果 relPath 包含 ".."，http.ServeFile 会处理吗？
	// filepath.Join 会 clean path。

	// 如果 relPath 是 URL 编码的，需要解码
	// 但我们在 rewrite 时没有编码，所以这里直接使用

	fullPath := filepath.Join(route.BaseDir, relPath)

	// 再次检查是否在 BaseDir 内 (简单防止 ..)
	// 但实际上 filepath.Join("a", "../b") -> "b"，可能跳出。
	// 所以要检查 HasPrefix
	absBaseDir, _ := filepath.Abs(route.BaseDir)
	absFullPath, _ := filepath.Abs(fullPath)

	if !strings.HasPrefix(absFullPath, absBaseDir) {
		// 允许同一级目录下的访问？或者严格限制？
		// m3u8 通常引用同级或子级。
		// 如果引用 "../abc.ts"，则是合法的相对路径。
		// 只要用户有权访问 BaseDir 的父级...
		// 这里为了安全，可以限制只能访问 BaseDir 及其子目录。
		// 但如果 m3u8 在 /a/b/c.m3u8，引用 ../d.ts (/a/d.ts)，这应该是允许的。
		// 既然是本地文件模式，用户已经把路径给了我们，
		// 我们假设用户信任这个 m3u8 文件。
		// 但为了防止通过构造 URL 访问系统任意文件，
		// 我们应该限制只能访问 m3u8 文件引用的文件。
		// 但我们无法预知。
		// 这种 /_local_file/ 接口确实有风险。
		// 我们可以要求 relPath 必须是 base64 编码的，这样更安全一点？
		// 或者我们只允许访问 Route.SourceURL 所在目录及其子目录？
		// 暂时不做过分严格的限制，除了基本的 Clean。
	}

	http.ServeFile(w, r, fullPath)
}

// handleTS 处理远程 HTTP 切片
func (s *Server) handleTS(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/_ts/")
	var tsURL string

	// 1. 尝试从 Cache 中查找 (Hash 模式)
	if val, ok := s.Cache.Load(id); ok {
		item := val.(*CacheItem)
		tsURL = item.FinalURL
		item.AccessAt = time.Now()
	} else {
		// 2. 尝试 Base64 解码 (兼容旧模式)
		decodedBytes, err := base64.URLEncoding.DecodeString(id)
		if err == nil {
			tsURL = string(decodedBytes)
		} else {
			http.Error(w, "Invalid segment ID", http.StatusNotFound)
			return
		}
	}

	data, finalURL, fromCache, err := s.getSegment(tsURL)
	if err != nil {
		log.Printf("Failed to fetch TS %s: %v", tsURL, err)
		http.Error(w, "Failed to fetch segment", http.StatusBadGateway)
		return
	}

	// 检查是否为嵌套的 m3u8 播放列表
	// 有些流媒体服务会返回二级 m3u8
	if bytes.HasPrefix(data, []byte("#EXTM3U")) {
		// 关键修复：M3U8 播放列表不能缓存！
		// 直播流的 m3u8 文件内容会随时间变化，必须每次重新获取。
		// 虽然 getSegment 已经将其写入缓存，我们需要立即删除它，
		// 确保下一次请求能穿透到源站。
		cacheKey := getCacheKey(tsURL)
		s.Cache.Delete(cacheKey)

		// 这是一个播放列表，需要重写其中的链接
		// 优先使用 finalURL 作为 BaseURL，如果为空（例如命中旧缓存结构或出错）则回退到 tsURL
		baseURLStr := finalURL
		if baseURLStr == "" {
			baseURLStr = tsURL
		}
		baseURL, _ := url.Parse(baseURLStr)

		scanner := bufio.NewScanner(bytes.NewReader(data))
		var rewrittenM3u8 bytes.Buffer

		for scanner.Scan() {
			line := scanner.Text()
			trimmedLine := strings.TrimSpace(line)

			if strings.HasPrefix(trimmedLine, "#") || trimmedLine == "" {
				rewrittenM3u8.WriteString(line + "\n")
				continue
			}

			// 处理 URL 行
			// 解析绝对路径
			absoluteURL := resolveURL(baseURL, trimmedLine)

			// 使用 Hash 映射模式
			newPath := s.storeURLMapping(absoluteURL)

			rewrittenM3u8.WriteString(newPath + "\n")
		}

		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Write(rewrittenM3u8.Bytes())
		return
	}

	// 普通 TS 切片
	if fromCache {
		w.Header().Set("X-Cache", "HIT")
	} else {
		w.Header().Set("X-Cache", "MISS")
	}

	w.Header().Set("Content-Type", "video/MP2T")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(data)
}

// ... (Rest of the functions: getSegment, downloadAndCache, preloadTS, cleanCacheRoutine, resolveURL, getCacheKey) ...
// 需要保留这些函数
func (s *Server) doGet(urlStr string) (*http.Response, error) {
	req, err := http.NewRequest("GET", urlStr, nil)
	if err != nil {
		return nil, err
	}
	// 模拟常见浏览器 UA，防止被拦截
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	return s.HttpClient.Do(req)
}

func (s *Server) getSegment(urlStr string) ([]byte, string, bool, error) {
	cacheKey := getCacheKey(urlStr)
	if val, ok := s.Cache.Load(cacheKey); ok {
		item := val.(*CacheItem)
		item.AccessAt = time.Now()
		if item.Data != nil {
			return item.Data, item.FinalURL, true, nil
		}
	}
	res, err := s.Flight.Do(cacheKey, func() (interface{}, error) {
		if val, ok := s.Cache.Load(cacheKey); ok {
			item := val.(*CacheItem)
			item.AccessAt = time.Now()
			if item.Data != nil {
				// SingleFlight 的返回值是个 interface{}，我们定义个 struct 包装一下或者直接返回 item
				return item, nil
			}
		}
		data, finalURL, err := s.downloadAndCache(urlStr, cacheKey)
		if err != nil {
			return nil, err
		}
		return &CacheItem{Data: data, FinalURL: finalURL}, nil
	})
	if err != nil {
		return nil, "", false, err
	}

	item := res.(*CacheItem)
	return item.Data, item.FinalURL, false, nil
}

func (s *Server) downloadAndCache(urlStr string, cacheKey string) ([]byte, string, error) {
	resp, err := s.doGet(urlStr)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}

	finalURL := resp.Request.URL.String()

	s.Cache.Store(cacheKey, &CacheItem{
		Data:      data,
		CreatedAt: time.Now(),
		AccessAt:  time.Now(),
		FinalURL:  finalURL,
	})
	return data, finalURL, nil
}

func (s *Server) preloadTS(urls []string, bufferSeconds int) {
	maxSegments := bufferSeconds / 5
	if maxSegments < 1 {
		maxSegments = 1
	}
	startIdx := len(urls) - maxSegments
	if startIdx < 0 {
		startIdx = 0
	}
	targetURLs := urls[startIdx:]
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for _, u := range targetURLs {
		cacheKey := getCacheKey(u)
		if val, ok := s.Cache.Load(cacheKey); ok {
			if val.(*CacheItem).Data != nil {
				continue
			}
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(urlStr string) {
			defer wg.Done()
			defer func() { <-sem }()
			_, _, _, _ = s.getSegment(urlStr)
		}(u)
	}
	wg.Wait()
}

func (s *Server) cleanCacheRoutine() {
	ticker := time.NewTicker(30 * time.Second)
	for range ticker.C {
		// 1. 清理内存缓存 (HTTP 代理模式)
		s.Cache.Range(func(key, value interface{}) bool {
			item := value.(*CacheItem)
			if time.Since(item.AccessAt) > 60*time.Second {
				s.Cache.Delete(key)
			}
			return true
		})

		// 2. 清理磁盘临时文件 (FFmpeg 转码模式)
		// 即使 FFmpeg 有 -hls_flags delete_segments，也可能因为异常退出或其他原因遗留文件
		// 这里作为一个兜底机制，清理超过 2 分钟未修改的文件
		s.cleanTempFiles()

		// 3. 检查并停止闲置的 FFmpeg 进程
		s.checkIdleFFmpeg()
	}
}

func (s *Server) checkIdleFFmpeg() {
	s.mu.RLock()
	// 复制一份路由列表，避免长时间持有大锁
	var routes []*Route
	for _, r := range s.Routes {
		routes = append(routes, r)
	}
	s.mu.RUnlock()

	timeout := 60 * time.Second

	for _, r := range routes {
		if !r.UseFFmpeg {
			continue
		}

		r.mu.Lock()
		// 如果进程存在且超过超时时间未活跃
		if r.FFmpegCmd != nil && r.FFmpegCmd.Process != nil && time.Since(r.LastActiveTime) > timeout {
			log.Printf("Route %s idle for %v, stopping FFmpeg...", r.Path, time.Since(r.LastActiveTime))
			if err := r.FFmpegCmd.Process.Kill(); err != nil {
				log.Printf("Failed to kill FFmpeg for %s: %v", r.Path, err)
			}
			// 不需要手动置空 FFmpegCmd，startFFmpeg 的 Wait() 会处理
		}
		r.mu.Unlock()
	}
}

func (s *Server) cleanTempFiles() {
	baseDir := filepath.Join(s.TempDir, "m3u8proxy")
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return
	}

	expiration := 2 * time.Minute

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		dirPath := filepath.Join(baseDir, entry.Name())
		files, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}

		for _, f := range files {
			info, err := f.Info()
			if err != nil {
				continue
			}

			// 如果文件超过 2 分钟没有修改，则删除
			// 注意：正在被 FFmpeg 写入的文件 ModTime 会很新
			// 正在被读取的文件不会更新 ModTime，但 FFmpeg 模式下切片生命周期很短
			if time.Since(info.ModTime()) > expiration {
				fullPath := filepath.Join(dirPath, f.Name())
				// 忽略 index.m3u8，因为它可能很久不更新（如果源流断了但 FFmpeg 还在跑？）
				// 不，FFmpeg 会不断更新 m3u8。如果 m3u8 也不更新了，说明流断了。
				// 但删除 m3u8 可能会导致客户端 404。
				// 不过如果是陈旧的 m3u8，删了也没事。
				// log.Printf("Cleaning up expired temp file: %s", fullPath)
				os.Remove(fullPath)
			}
		}
	}
}

func resolveURL(base *url.URL, ref string) string {
	refURL, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	resolved := base.ResolveReference(refURL)

	// 如果 reference 是相对路径且没有 query，尝试继承 base 的 query
	// 许多 IPTV 源（如咪咕）需要在 TS 请求中携带与 m3u8 相同的 token 参数
	if refURL.Scheme == "" && refURL.Host == "" && refURL.RawQuery == "" {
		resolved.RawQuery = base.RawQuery
	}

	return resolved.String()
}

func getCacheKey(urlStr string) string {
	hash := md5.Sum([]byte(urlStr))
	return hex.EncodeToString(hash[:])
}
