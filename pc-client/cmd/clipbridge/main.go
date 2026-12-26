package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"clipbridge/internal/auth"
	"clipbridge/internal/clipboard"
	"clipbridge/internal/config"
	"clipbridge/internal/discovery"
	"clipbridge/internal/history"
	"clipbridge/internal/server"
	"clipbridge/internal/tray"
	"clipbridge/internal/webui"
)

func main() {
	configDir := flag.String("config-dir", "", "config directory")
	headless := flag.Bool("headless", false, "run without system tray")
	pairOnce := flag.Bool("pair-once", false, "open a single 120s pairing window on startup (headless test helper)")
	uiWindow := flag.String("ui-window", "", "internal standalone WebView2 UI window url")
	flag.Parse()

	// 独立 UI 子进程模式：仅负责显示 WebView2 窗口，关窗即退出，确保主后台进程常驻内存 < 1-2MB。
	if *uiWindow != "" {
		webui.RunStandaloneWindow(*uiWindow)
		return
	}

	// 限制后台同步服务并发核数，显著减少常驻 OS 线程与调度栈开销；
	// 收紧 Go 堆内存软上限，配合事件驱动内存优化器实现超低常驻占用。
	if runtime.NumCPU() > 2 {
		runtime.GOMAXPROCS(2)
	}
	debug.SetGCPercent(30)
	debug.SetMemoryLimit(10 << 20)

	// Prevent duplicate ClipBridge instances from fighting over ports 28473/28474.
	if !*headless {
		if mutexName, err := windows.UTF16PtrFromString("Local\\ClipBridgeSingleInstance"); err == nil {
			h, err := windows.CreateMutex(nil, false, mutexName)
			if err == windows.ERROR_ALREADY_EXISTS {
				if h != 0 {
					_ = windows.CloseHandle(h)
				}
				tray.NotifyRunningInstance()
				return
			}
			if h != 0 {
				defer windows.CloseHandle(h)
			}
		}
		_ = unsafe.Sizeof(0)
	}

	dir := *configDir
	if dir == "" {
		dir = config.DefaultDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatalf("mkdir config dir: %v", err)
	}

	store, err := config.NewStore(dir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	cert, fp, err := auth.EnsureTLSCert(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if err != nil {
		log.Fatalf("tls cert: %v", err)
	}

	authMgr := auth.NewManager(fp)
	hist, err := history.NewPersistentStore(dir)
	if err != nil {
		log.Printf("history store warning (falling back to memory): %v", err)
		hist = history.NewRing(history.MaxItems)
	}
	echo := &history.EchoGuard{}

	memTrimCh := make(chan struct{}, 1)
	requestMemTrim := func() {
		select {
		case memTrimCh <- struct{}{}:
		default:
		}
	}

	srv := server.NewServer(store, authMgr, hist, echo, cert, fp)
	srv.OnMemoryActivity = requestMemTrim
	disc := discovery.NewService(store, authMgr, fp)

	var clipMon *clipboard.Monitor
	clipMon = clipboard.NewMonitor(func(ev clipboard.Event) {
		if store.IsPaused() {
			return
		}
		var raw []byte
		if ev.Type == "text" {
			raw = []byte(ev.Text)
			if len(raw) == 0 || len(raw) > history.MaxTextBytes {
				return
			}
		} else if ev.Type == "image" {
			raw = ev.ImagePNG
			if len(raw) == 0 || len(raw) > history.MaxImageBytes {
				return
			}
		} else {
			return
		}
		h := history.ComputeHash(ev.Type, raw)
		if echo.ShouldSuppress(h) {
			return
		}
		item := history.Item{
			ID:        newID(),
			Type:      ev.Type,
			Hash:      h,
			Origin:    store.Get().PCName,
			Text:      ev.Text,
			ImagePNG:  ev.ImagePNG,
			Width:     ev.Width,
			Height:    ev.Height,
			Timestamp: time.Now().Unix(),
		}
		hist.Add(item)
		srv.BroadcastLocalClip(item)
		if item.Type == "image" {
			requestMemTrim()
		}
	})

	applyItemToClipboard := func(it history.Item) {
		echo.MarkApplied(it.Hash)
		if it.Type == "text" {
			_ = clipMon.WriteText(it.Text)
		} else if it.Type == "image" && len(it.ImagePNG) > 0 {
			_ = clipMon.WriteImagePNG(it.ImagePNG)
		}
	}

	srv.OnRemoteClip = func(it history.Item) {
		applyItemToClipboard(it)
	}

	panel := webui.New(store, authMgr, hist, srv, func(it history.Item) {
		applyItemToClipboard(it)
		srv.BroadcastLocalClip(it)
	})
	panel.OnWindowClosed = requestMemTrim

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var tr *tray.Tray
	updateTrayStatus := func() {
		if tr == nil {
			return
		}
		if store.IsPaused() {
			tr.UpdateStatus(tray.StatusPaused, "ClipBridge · 同步已暂停")
			return
		}
		peers := srv.ConnectedPeers()
		if len(peers) > 0 {
			tr.UpdateStatus(tray.StatusConnected, fmt.Sprintf("ClipBridge · 已连接 %s", peers[0]))
		} else {
			tr.UpdateStatus(tray.StatusDisconnected, "ClipBridge · 等待红米连入 WiFi")
		}
	}

	srv.OnStatusChange = func(_ int, _ string) {
		updateTrayStatus()
	}

	srv.OnFileReceived = func(rec history.FileRecord) {
		if tr != nil {
			title := fmt.Sprintf("收到来自 %s 的文件", rec.FromDevice)
			body := fmt.Sprintf("%s (%s) · 点击打开所在位置", rec.Name, formatByteSize(rec.Size))
			pathCopy := rec.Path
			tr.ShowBalloon(title, body, func() {
				openExplorerSelect(pathCopy)
			})
		}
	}

	panelURL, err := panel.Start(ctx)
	if err != nil {
		log.Fatalf("start webui: %v", err)
	}
	if *headless {
		log.Printf("ClipBridge headless started. Panel: %s", panelURL)
		if *pairOnce {
			pInfo := authMgr.StartPairing()
			log.Printf("PAIR_WINDOW_OPEN code=%s fp16=%s", pInfo.Code, pInfo.CertFP[:16])
		}
	}

	if err := disc.Start(ctx); err != nil {
		log.Printf("discovery warning: %v", err)
	}
	go func() {
		if err := srv.Start(ctx); err != nil {
			log.Printf("wss server exited: %v", err)
		}
	}()
	go func() {
		if err := clipMon.Start(ctx); err != nil {
			log.Printf("clipboard monitor exited: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		cancel()
	}()
	go startMemoryTrimmer(ctx, memTrimCh)

	if *headless {
		<-ctx.Done()
		_ = srv.Stop()
		disc.Stop()
		return
	}

	exePath, _ := os.Executable()
	tr = tray.New(tray.Callbacks{
		OnOpenPanel: func() { panel.OpenBrowser() },
		OnOpenDownloads: func() {
			recvDir := store.Get().ReceiveDir
			if recvDir == "" {
				recvDir = config.DefaultDownloadsDir()
			}
			_ = os.MkdirAll(recvDir, 0o755)
			_ = exec.Command(explorerExePath(), filepath.Clean(recvDir)).Start()
		},
		OnStartPairing: func() {
			authMgr.StartPairing()
			panel.OpenBrowser()
		},
		OnTogglePause: func() {
			_ = store.SetPaused(!store.IsPaused())
			updateTrayStatus()
		},
		OnToggleAutostart: func() {
			_ = config.SetAutostart(!config.IsAutostartEnabled(), exePath)
		},
		OnQuit:      func() { cancel() },
		IsPaused:    func() bool { return store.IsPaused() },
		IsAutostart: func() bool { return config.IsAutostartEnabled() },
		StatusText: func() string {
			if store.IsPaused() {
				return "状态: 已暂停同步"
			}
			peers := srv.ConnectedPeers()
			if len(peers) > 0 {
				return "状态: 已连接 " + peers[0]
			}
			return "状态: 等待安卓设备连入 WiFi"
		},
	})
	_ = tr.Run(ctx)
	cancel()
	_ = srv.Stop()
	disc.Stop()
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var procSetProcessWorkingSetSize = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetProcessWorkingSetSize")

func trimProcessMemory() {
	debug.FreeOSMemory()
	h, err := windows.GetCurrentProcess()
	if err == nil {
		negOne := ^uintptr(0)
		_, _, _ = procSetProcessWorkingSetSize.Call(uintptr(h), negOne, negOne)
	}
}

// startMemoryTrimmer 采用事件驱动 + 空闲低频自适应策略：
// 1. 收到大图/文件同步或独立 UI 窗口关闭信号后，防抖 8 秒立即归还峰值内存；
// 2. 静默空闲时仅每 10 分钟检查一次，若堆占用低于 3 MiB 则跳过 GC，避免空闲 CPU 唤醒。
func startMemoryTrimmer(ctx context.Context, triggerCh <-chan struct{}) {
	const idleHeapThreshold = 3 << 20

	first := time.NewTimer(15 * time.Second)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
		trimProcessMemory()
	}

	var debounce *time.Timer
	var debounceC <-chan time.Time
	idleTicker := time.NewTicker(10 * time.Minute)
	defer idleTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			if debounce != nil {
				debounce.Stop()
			}
			return
		case <-triggerCh:
			if debounce == nil {
				debounce = time.NewTimer(8 * time.Second)
				debounceC = debounce.C
			} else {
				if !debounce.Stop() {
					select {
					case <-debounce.C:
					default:
					}
				}
				debounce.Reset(8 * time.Second)
				debounceC = debounce.C
			}
		case <-debounceC:
			debounceC = nil
			trimProcessMemory()
		case <-idleTicker.C:
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapInuse >= idleHeapThreshold {
				trimProcessMemory()
			}
		}
	}
}

func explorerExePath() string {
	if sr := os.Getenv("SystemRoot"); sr != "" {
		return filepath.Join(sr, "explorer.exe")
	}
	return `C:\Windows\explorer.exe`
}

func openExplorerSelect(filePath string) {
	if filePath == "" {
		return
	}
	// Pass /select,<path> as separate arg to %SystemRoot%\explorer.exe (no shell interpolation).
	_ = exec.Command(explorerExePath(), "/select,"+filepath.Clean(filePath)).Start()
}

func formatByteSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
