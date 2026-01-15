package main

import (
	"flag"
	"log"
	"m3u8proxy/proxy"
	"net/http"
	_ "net/http/pprof" // 注册 pprof 路由
	"os"
	"strconv"
)

func main() {
	// 启动 pprof 分析服务器 (端口 6060)
	go func() {
		log.Println("Pprof debug server started on :6060")
		if err := http.ListenAndServe("0.0.0.0:6060", nil); err != nil {
			log.Printf("Pprof server failed: %v", err)
		}
	}()

	// 辅助函数：获取环境变量或默认值
	getEnv := func(key, fallback string) string {
		if value, ok := os.LookupEnv(key); ok {
			return value
		}
		return fallback
	}

	// 1. 定义命令行参数 (优先级: Flag > Env > Default)
	// 使用环境变量作为 Flag 的默认值，从而实现完美的优先级回退
	var (
		port       int
		authUser   string
		authPass   string
		routesPath string
		tempDir    string
		vcodec     string
		preset     string
	)

	// 解析 PORT 环境变量用于默认值 (默认为 8080)
	defaultPort, _ := strconv.Atoi(getEnv("PORT", "8080"))
	if defaultPort == 0 {
		defaultPort = 8080
	}

	flag.IntVar(&port, "port", defaultPort, "Server port (default: 8080 or PORT env)")
	flag.StringVar(&authUser, "user", getEnv("AUTH_USER", "admin"), "Authentication username")
	flag.StringVar(&authPass, "pass", getEnv("AUTH_PASS", "123456"), "Authentication password")
	flag.StringVar(&routesPath, "routes", getEnv("ROUTES_PATH", ""), "Path to routes.json")
	flag.StringVar(&tempDir, "temp", getEnv("TEMP_DIR", ""), "Temporary directory for segments")
	flag.StringVar(&vcodec, "vcodec", getEnv("FFMPEG_VCODEC", "auto"), "FFmpeg video codec (e.g. auto, libx264, h264_nvenc, copy)")
	flag.StringVar(&preset, "preset", getEnv("FFMPEG_PRESET", "ultrafast"), "FFmpeg preset (e.g. ultrtrafast, fast)")

	flag.Parse()

	// 2. 应用配置
	proxy.SetProt(port)
	proxy.SetFFmpegOptions(vcodec, preset)

	// 设置管理后台认证信息
	if authUser == "admin" && authPass == "123456" {
		log.Println("Using default authentication: admin/123456 (You can change this via -user/-pass flags or AUTH_USER/AUTH_PASS env)")
	}
	proxy.SetManagerAuth(authUser, authPass)

	// 设置路由数据库路径
	if routesPath != "" {
		proxy.SetRoutesDBPath(routesPath)
	}

	// 设置临时目录
	if tempDir != "" {
		proxy.SetTempDir(tempDir)
	}

	// 3. 启动代理
	if err := proxy.Start(); err != nil {
		log.Fatal(err)
	}
}
