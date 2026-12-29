package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"clipbridge/internal/auth"
	"clipbridge/internal/config"
	"clipbridge/internal/discovery"
	"clipbridge/internal/history"
	"clipbridge/internal/server"
	"github.com/skip2/go-qrcode"
)

type Panel struct {
	cfg            *config.Store
	authMgr        *auth.Manager
	hist           *history.Ring
	srv            *server.Server
	onCopyItem     func(history.Item)
	OnWindowClosed func()
	token          string
	otkMu          sync.Mutex
	otkMap         map[string]time.Time
	addr           string
	httpSrv        *http.Server
}

func New(cfg *config.Store, authMgr *auth.Manager, hist *history.Ring, srv *server.Server, onCopyItem func(history.Item)) *Panel {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return &Panel{
		cfg:        cfg,
		authMgr:    authMgr,
		hist:       hist,
		srv:        srv,
		onCopyItem: onCopyItem,
		token:      hex.EncodeToString(b),
		otkMap:     make(map[string]time.Time),
	}
}

func (p *Panel) issueOneTimeKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	k := hex.EncodeToString(b)
	now := time.Now()
	p.otkMu.Lock()
	for old, exp := range p.otkMap {
		if now.After(exp) {
			delete(p.otkMap, old)
		}
	}
	p.otkMap[k] = now.Add(30 * time.Second)
	p.otkMu.Unlock()
	return k
}

func (p *Panel) consumeOneTimeKey(k string) bool {
	if k == "" {
		return false
	}
	now := time.Now()
	p.otkMu.Lock()
	defer p.otkMu.Unlock()
	exp, ok := p.otkMap[k]
	if !ok {
		return false
	}
	delete(p.otkMap, k)
	return !now.After(exp)
}

func (p *Panel) Start(ctx context.Context) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	p.addr = ln.Addr().String()
	mux := http.NewServeMux()
	mux.HandleFunc("/", p.withSecurity(p.handleIndex))
	mux.HandleFunc("/api/status", p.withSecurity(p.handleStatus))
	mux.HandleFunc("/api/pair/start", p.withSecurity(p.handlePairStart))
	mux.HandleFunc("/api/pair/stop", p.withSecurity(p.handlePairStop))
	mux.HandleFunc("/api/pair/qr", p.withSecurity(p.handlePairQR))
	mux.HandleFunc("/api/pause", p.withSecurity(p.handlePause))
	mux.HandleFunc("/api/history", p.withSecurity(p.handleHistory))
	mux.HandleFunc("/api/history/image", p.withSecurity(p.handleHistoryImage))
	mux.HandleFunc("/api/history/copy", p.withSecurity(p.handleHistoryCopy))
	mux.HandleFunc("/api/history/clear", p.withSecurity(p.handleHistoryClear))
	mux.HandleFunc("/api/files", p.withSecurity(p.handleFiles))
	mux.HandleFunc("/api/files/open", p.withSecurity(p.handleFileOpen))
	mux.HandleFunc("/api/files/send", p.withSecurity(p.handleFileSend))
	mux.HandleFunc("/api/devices/revoke", p.withSecurity(p.handleDeviceRevoke))

	p.httpSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.httpSrv.Shutdown(shCtx)
	}()
	go func() { _ = p.httpSrv.Serve(ln) }()
	return fmt.Sprintf("http://%s/", p.addr), nil
}

func (p *Panel) OpenBrowser() {
	if p.addr == "" {
		return
	}
	if FocusExistingWindow() {
		return
	}
	u := fmt.Sprintf("http://%s/?otk=%s", p.addr, p.issueOneTimeKey())
	if exe, err := os.Executable(); err == nil && exe != "" {
		cmd := exec.Command(exe, "--ui-window", u)
		if err := cmd.Start(); err == nil {
			go func() {
				_ = cmd.Wait()
				if p.OnWindowClosed != nil {
					p.OnWindowClosed()
				}
			}()
			return
		}
	}
	_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
}

func (p *Panel) withSecurity(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, port, _ := net.SplitHostPort(p.addr)
		validHost := r.Host == "127.0.0.1:"+port || r.Host == "localhost:"+port
		if !validHost {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if orig := r.Header.Get("Origin"); orig != "" {
			if orig != "http://127.0.0.1:"+port && orig != "http://localhost:"+port {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		if r.URL.Path == "/" {
			otk := r.URL.Query().Get("otk")
			qt := r.URL.Query().Get("t")
			if p.consumeOneTimeKey(otk) || (qt != "" && subtle.ConstantTimeCompare([]byte(qt), []byte(p.token)) == 1) {
				http.SetCookie(w, &http.Cookie{
					Name:     "cb_token",
					Value:    p.token,
					Path:     "/",
					HttpOnly: true,
					SameSite: http.SameSiteStrictMode,
				})
				http.Redirect(w, r, "/", http.StatusFound)
				return
			}
		}
		authorized := false
		if c, err := r.Cookie("cb_token"); err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(p.token)) == 1 {
			authorized = true
		}
		if ht := r.Header.Get("X-Local-Token"); ht != "" && subtle.ConstantTimeCompare([]byte(ht), []byte(p.token)) == 1 {
			authorized = true
		}
		if !authorized {
			http.Error(w, "unauthorized", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

func (p *Panel) handleStatus(w http.ResponseWriter, r *http.Request) {
	c := p.cfg.Get()
	pInfo, pActive := p.authMgr.CurrentPairing()
	exp := 0
	code := ""
	fpShort := ""
	if pActive {
		exp = int(time.Until(pInfo.ExpiresAt).Seconds())
		if exp < 0 {
			exp = 0
		}
		code = pInfo.Code
		if len(pInfo.CertFP) >= 16 {
			fp := strings.ToUpper(pInfo.CertFP[:16])
			fpShort = fp[0:4] + "-" + fp[4:8] + "-" + fp[8:12] + "-" + fp[12:16]
		} else if len(pInfo.CertFP) >= 8 {
			fpShort = strings.ToUpper(pInfo.CertFP[:8])
		}
	}
	paired := make([]string, 0, len(c.PairedDevices))
	pairedList := make([]map[string]any, 0, len(c.PairedDevices))
	for _, d := range c.PairedDevices {
		paired = append(paired, d.Name)
		pairedList = append(pairedList, map[string]any{
			"id":   d.DeviceID,
			"name": d.Name,
		})
	}
	writeJSON(w, map[string]any{
		"connected_peers": p.srv.ConnectedPeers(),
		"paused":          p.cfg.IsPaused(),
		"lan_ip":          discovery.GetPreferredLANIP(),
		"ws_port":         c.WSPort,
		"pc_name":         c.PCName,
		"pairing_active":  pActive,
		"pair_code":       code,
		"cert_fp_short":   fpShort,
		"pair_expires_in": exp,
		"paired_devices":  paired,
		"paired_list":     pairedList,
		"receive_dir":     c.ReceiveDir,
		"history_count":   p.hist.Count(),
	})
}

func (p *Panel) handleDeviceRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	if err := p.cfg.RemovePairedDevice(id); err != nil {
		http.Error(w, "revoke failed", http.StatusInternalServerError)
		return
	}
	p.srv.DisconnectDevice(id)
	writeJSON(w, map[string]any{"ok": true})
}

func (p *Panel) handlePairStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	info := p.authMgr.StartPairing()
	writeJSON(w, map[string]any{"code": info.Code, "expires_in": int(time.Until(info.ExpiresAt).Seconds())})
}

func (p *Panel) handlePairStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p.authMgr.StopPairing()
	writeJSON(w, map[string]any{"ok": true})
}

func (p *Panel) handlePairQR(w http.ResponseWriter, r *http.Request) {
	info, ok := p.authMgr.CurrentPairing()
	if !ok {
		http.Error(w, "pairing inactive", http.StatusNotFound)
		return
	}
	c := p.cfg.Get()
	payload, _ := json.Marshal(map[string]any{
		"ip":    discovery.GetPreferredLANIP(),
		"port":  c.WSPort,
		"token": info.Token,
		"code":  info.Code,
		"fp":    info.CertFP,
		"name":  c.PCName,
	})
	pngBytes, err := qrcode.Encode(string(payload), qrcode.Medium, 256)
	if err != nil {
		http.Error(w, "qr error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(pngBytes)
}

func (p *Panel) handlePause(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	next := !p.cfg.IsPaused()
	_ = p.cfg.SetPaused(next)
	writeJSON(w, map[string]any{"paused": next})
}

func (p *Panel) handleHistory(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if qr := []rune(q); len(qr) > 128 {
		q = string(qr[:128])
	}
	itemType := strings.TrimSpace(r.URL.Query().Get("type"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	items, total := p.hist.Search(q, itemType, offset, limit)
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		runes := []rune(it.Text)
		preview := it.Text
		if len(runes) > 240 {
			preview = string(runes[:240]) + "…"
		}
		out = append(out, map[string]any{
			"id":        it.ID,
			"type":      it.Type,
			"origin":    it.Origin,
			"text":      preview,
			"has_image": it.Type == "image" && (len(it.ImagePNG) > 0 || it.ImagePath != ""),
			"width":     it.Width,
			"height":    it.Height,
			"timestamp": it.Timestamp,
		})
	}
	writeJSON(w, map[string]any{
		"items":     out,
		"total":     total,
		"all_count": p.hist.Count(),
	})
}

func (p *Panel) handleFiles(w http.ResponseWriter, r *http.Request) {
	recs := p.hist.ListFileRecords(50)
	if recs == nil {
		recs = []history.FileRecord{}
	}
	writeJSON(w, map[string]any{
		"receive_dir": p.cfg.Get().ReceiveDir,
		"files":       recs,
	})
}

func explorerExePath() string {
	if sr := os.Getenv("SystemRoot"); sr != "" {
		return filepath.Join(sr, "explorer.exe")
	}
	return `C:\Windows\explorer.exe`
}

func (p *Panel) handleFileOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	recvDir := p.cfg.Get().ReceiveDir
	if recvDir == "" {
		recvDir = config.DefaultDownloadsDir()
	}
	if r.URL.Query().Get("dir") == "1" {
		_ = os.MkdirAll(recvDir, 0o755)
		_ = exec.Command(explorerExePath(), filepath.Clean(recvDir)).Start()
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	rec, ok := p.hist.GetFileRecord(id)
	if !ok || rec.Path == "" {
		http.NotFound(w, r)
		return
	}
	realRecv, err := filepath.EvalSymlinks(recvDir)
	if err != nil {
		http.Error(w, "receive directory unavailable", http.StatusInternalServerError)
		return
	}
	cleanTarget := filepath.Clean(rec.Path)
	rel, err := filepath.Rel(realRecv, cleanTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		http.Error(w, "forbidden path", http.StatusForbidden)
		return
	}
	_ = exec.Command(explorerExePath(), "/select,"+cleanTarget).Start()
	writeJSON(w, map[string]any{"ok": true})
}

func (p *Panel) handleFileSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimSpace(r.Header.Get("X-File-Name"))
	if name == "" {
		name = strings.TrimSpace(r.URL.Query().Get("name"))
	}
	if name == "" {
		name = "file.bin"
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("device_id"))
	id, sent, err := p.srv.OfferFileToDevices(name, r.Body, targetID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "id": id, "sent_to": sent})
}

func (p *Panel) handleHistoryImage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	it, ok := p.hist.Get(id)
	if !ok || len(it.ImagePNG) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(it.ImagePNG)
}

func (p *Panel) handleHistoryCopy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	it, ok := p.hist.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if p.onCopyItem != nil {
		p.onCopyItem(it)
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (p *Panel) handleHistoryClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p.hist.Clear()
	writeJSON(w, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func (p *Panel) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexHTML))
}

const indexHTML = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>ClipBridge</title><link rel="icon" type="image/svg+xml" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 64 64'%3E%3Cdefs%3E%3ClinearGradient id='g' x1='0' y1='0' x2='1' y2='1'%3E%3Cstop offset='0' stop-color='%230EA5E9'/%3E%3Cstop offset='.52' stop-color='%230A84FF'/%3E%3Cstop offset='1' stop-color='%235E5CE6'/%3E%3C/linearGradient%3E%3C/defs%3E%3Crect x='2' y='2' width='60' height='60' rx='17' fill='url(%23g)'/%3E%3Cpath d='M16 28Q32 15 47 27M41 22l7 5-7 4M48 37Q32 50 17 38M23 34l-7 4 7 5' fill='none' stroke='%23fff' stroke-width='4.4' stroke-linecap='round' stroke-linejoin='round'/%3E%3Ccircle cx='32' cy='32.5' r='3' fill='%23fff'/%3E%3C/svg%3E"><style>
:root,html[data-theme="light"]{
  --bg:rgba(244,246,252,0.26);
  --glass:rgba(255,255,255,0.56);
  --glass-hover:rgba(255,255,255,0.74);
  --glass-border:rgba(255,255,255,0.68);
  --glass-rim:rgba(255,255,255,0.92);
  --glass-shadow:0 10px 30px rgba(15,23,42,0.08),0 1px 2px rgba(15,23,42,0.04);
  --field:rgba(255,255,255,0.48);
  --seg:rgba(120,120,128,0.14);
  --seg-active:rgba(255,255,255,0.86);
  --thumb-bg:linear-gradient(180deg,rgba(255,255,255,0.84) 0%,rgba(255,255,255,0.46) 55%,rgba(255,255,255,0.62) 100%);
  --thumb-border:rgba(255,255,255,0.88);
  --thumb-shadow:inset 0 1.5px 1px rgba(255,255,255,0.96),inset 0 -1.5px 2px rgba(0,122,255,0.12),0 3px 12px rgba(0,0,0,0.10);
  --text:#111114;--muted:rgba(28,28,34,0.58);--border:rgba(60,60,67,0.12);
  --accent:#007aff;--ok:#28b84d;--warn:#f59e0b;--danger:#ff3b30;
  --caustic:rgba(255,255,255,0.46);
  --ease-out:cubic-bezier(0.23,1,0.32,1);
}
html[data-theme="dark"]{
  --bg:rgba(10,11,15,0.36);
  --glass:rgba(32,34,40,0.52);
  --glass-hover:rgba(48,50,58,0.68);
  --glass-border:rgba(255,255,255,0.18);
  --glass-rim:rgba(255,255,255,0.28);
  --glass-shadow:0 12px 34px rgba(0,0,0,0.42),0 1px 2px rgba(0,0,0,0.28);
  --field:rgba(40,42,48,0.58);
  --seg:rgba(255,255,255,0.09);
  --seg-active:rgba(255,255,255,0.22);
  --thumb-bg:linear-gradient(180deg,rgba(255,255,255,0.30) 0%,rgba(255,255,255,0.13) 55%,rgba(255,255,255,0.21) 100%);
  --thumb-border:rgba(255,255,255,0.36);
  --thumb-shadow:inset 0 1.5px 1px rgba(255,255,255,0.48),inset 0 -1.5px 2px rgba(10,132,255,0.24),0 4px 14px rgba(0,0,0,0.46);
  --text:#f5f5f7;--muted:rgba(235,235,245,0.62);--border:rgba(255,255,255,0.10);
  --accent:#0a84ff;--ok:#30d158;--warn:#ff9f0a;--danger:#ff453a;
  --caustic:rgba(255,255,255,0.15);
}
*{box-sizing:border-box;-webkit-user-select:none;user-select:none}
input,pre{-webkit-user-select:text;user-select:text}
html{background:transparent}
body{margin:0;min-height:100vh;font-family:-apple-system,BlinkMacSystemFont,"SF Pro Text","Segoe UI",sans-serif;background:var(--bg);color:var(--text);padding:18px 20px 28px;-webkit-font-smoothing:antialiased;overflow-y:overlay}
.wrap{max-width:680px;margin:0 auto;display:grid;gap:14px}
.topbar{display:flex;align-items:center;justify-content:space-between;gap:12px;padding:10px 14px;border-radius:16px;background:var(--glass);border:1px solid var(--glass-border);box-shadow:inset 0 1px 0 var(--glass-rim),var(--glass-shadow);backdrop-filter:blur(26px) saturate(190%);-webkit-backdrop-filter:blur(26px) saturate(190%)}
.status-wrap{display:flex;align-items:center;gap:10px;min-width:0}
.brand-mark{width:30px;height:30px;flex:none;border-radius:9px;box-shadow:0 4px 12px rgba(10,132,255,0.28),inset 0 1px 0 rgba(255,255,255,0.55);display:block}
.st-head{display:flex;align-items:center;gap:7px;min-width:0}
.dot{width:8px;height:8px;border-radius:50%;flex:none;background:var(--muted);transition:background-color 180ms ease}
.dot.on{background:var(--ok);box-shadow:0 0 8px rgba(48,209,88,0.55)}.dot.paused{background:var(--warn)}
.st-title{font-size:15px;font-weight:600;letter-spacing:-0.01em;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.st-sub{font-size:12px;color:var(--muted);margin-top:1px}
.actions{display:flex;align-items:center;gap:6px;flex:none}
button{border:1px solid var(--glass-border);background:var(--glass);color:var(--accent);padding:6px 12px;border-radius:999px;cursor:pointer;font-size:13px;font-weight:600;box-shadow:inset 0 1px 0 var(--glass-rim);backdrop-filter:blur(18px) saturate(170%);-webkit-backdrop-filter:blur(18px) saturate(170%);transition:transform 120ms var(--ease-out),background-color 140ms ease,color 140ms ease,opacity 120ms ease}
button:hover{background:var(--glass-hover)}
button:active{transform:scale(0.97);opacity:0.82}
button.primary{background:linear-gradient(135deg,#0ea5e9 0%,#0a84ff 52%,#5e5ce6 100%);border-color:rgba(255,255,255,0.44);color:#fff;box-shadow:inset 0 1px 0 rgba(255,255,255,0.5),0 4px 14px rgba(10,132,255,0.32)}
button.primary:hover{opacity:0.94}
button.teal{background:linear-gradient(135deg,rgba(6,182,212,0.16),rgba(48,209,88,0.14));border-color:rgba(6,182,212,0.36);color:#0891b2}
html[data-theme="dark"] button.teal{color:#5eead4;border-color:rgba(94,234,212,0.32)}
button.ghost{border-color:transparent;background:transparent;box-shadow:none;backdrop-filter:none;color:var(--muted);padding:5px 9px;font-weight:500}
button.ghost:hover{color:var(--text);background:var(--seg)}
button.danger{color:var(--danger)}
button.copied{background:rgba(52,199,89,0.20);border-color:rgba(52,199,89,0.45);color:var(--ok)}
.card{position:relative;overflow:hidden;background:var(--glass);border:1px solid var(--glass-border);border-radius:16px;padding:14px 16px;box-shadow:inset 0 1px 0 var(--glass-rim),inset 0 -1px 0 rgba(255,255,255,0.12),var(--glass-shadow);backdrop-filter:blur(28px) saturate(195%);-webkit-backdrop-filter:blur(28px) saturate(195%)}
.card::before{content:"";position:absolute;inset:0;pointer-events:none;background:radial-gradient(260px circle at var(--gx,-200px) var(--gy,-200px),var(--caustic),transparent 65%);opacity:0;transition:opacity 200ms var(--ease-out)}
.card:hover::before{opacity:1}
.pair-card{display:none;animation:enter 180ms var(--ease-out)}
.pair-card.open{display:block}
@keyframes enter{from{opacity:0;transform:scale(0.98)}to{opacity:1;transform:scale(1)}}
.row{display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap}
.code{font-size:26px;font-weight:700;letter-spacing:6px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;margin:6px 0}
.muted{color:var(--muted);font-size:12px}
.dev-strip{display:flex;align-items:center;gap:6px;flex-wrap:wrap;margin-top:8px}
.dev-pill{font-size:12px;padding:4px 10px;border-radius:999px;background:var(--field);color:var(--text);font-weight:500}
.search-bar{display:flex;align-items:center;gap:10px}
input.search{flex:1;min-width:0;padding:8px 14px;border-radius:999px;border:1px solid var(--glass-border);background:var(--field);color:var(--text);font-size:14px;outline:none;box-shadow:inset 0 1px 0 var(--glass-rim);backdrop-filter:blur(20px) saturate(170%);-webkit-backdrop-filter:blur(20px) saturate(170%);transition:box-shadow 140ms ease,background-color 140ms ease}
input.search:focus{background:var(--glass-hover);box-shadow:inset 0 1px 0 var(--glass-rim),0 0 0 2.5px rgba(0,122,255,0.32)}
.seg{position:relative;display:inline-flex;background:var(--seg);border:1px solid var(--glass-border);padding:3px;border-radius:999px;gap:0;flex:none;backdrop-filter:blur(20px) saturate(180%);-webkit-backdrop-filter:blur(20px) saturate(180%);box-shadow:inset 0 1px 2px rgba(0,0,0,0.08);touch-action:none;cursor:grab}
.seg.dragging{cursor:grabbing}
.seg-thumb{position:absolute;top:3px;left:3px;bottom:3px;border-radius:999px;pointer-events:none;z-index:1;
  background:var(--thumb-bg);
  border:1px solid var(--thumb-border);
  box-shadow:var(--thumb-shadow);
  backdrop-filter:blur(10px) saturate(220%) brightness(1.06);-webkit-backdrop-filter:blur(10px) saturate(220%) brightness(1.06);
  transform:translate3d(var(--tx,0px),0,0) scaleX(var(--sx,1)) scaleY(var(--sy,1));
  transition:transform 280ms cubic-bezier(0.22,1.16,0.36,1),box-shadow 180ms var(--ease-out);
  overflow:hidden;will-change:transform}
.seg.dragging .seg-thumb{
  transition:none;
  box-shadow:inset 0 2px 2px rgba(255,255,255,0.98),inset 0 -2px 4px rgba(10,132,255,0.26),0 6px 20px rgba(0,122,255,0.22),0 2px 8px rgba(0,0,0,0.14);
}
.seg-thumb::before{content:"";position:absolute;inset:-40% -30%;pointer-events:none;
  background:linear-gradient(calc(108deg + var(--tilt,0deg)),transparent 22%,rgba(120,210,255,0.38) 40%,rgba(255,255,255,0.92) 50%,rgba(195,165,255,0.32) 60%,transparent 78%);
  transform:translateX(var(--refract,0%));
  opacity:calc(0.28 + var(--energy,0)*0.72);
  transition:opacity 180ms var(--ease-out);
  mix-blend-mode:screen}
.seg-thumb::after{content:"";position:absolute;inset:0;border-radius:inherit;pointer-events:none;
  background:radial-gradient(60% 80% at calc(50% + var(--caustic-x,0%)) 15%,rgba(255,255,255,0.75),transparent 70%);
  opacity:calc(0.45 + var(--energy,0)*0.55)}
.seg button{position:relative;z-index:2;border:none;box-shadow:none;backdrop-filter:none;background:transparent;color:var(--muted);padding:5px 14px;border-radius:999px;font-size:12px;font-weight:500;transition:color 140ms ease;cursor:inherit}
.seg button:hover{background:transparent;color:var(--text)}
.seg button:active{transform:none;opacity:1}
.seg button.active{background:transparent;color:var(--text);font-weight:600;box-shadow:none}
.sec-head{display:flex;align-items:center;justify-content:space-between;padding:0 6px 6px}
.sec-title{font-size:12px;font-weight:600;color:var(--muted)}
.list{display:grid;gap:0}
.item{border-top:1px solid var(--border);padding:11px 2px;display:flex;justify-content:space-between;align-items:flex-start;gap:12px}
.item:first-child{border-top:none;padding-top:2px}
.item:last-child{padding-bottom:2px}
.item pre{margin:0;white-space:pre-wrap;word-break:break-word;font-family:inherit;font-size:14px;line-height:1.45;max-height:84px;overflow:hidden}
.item img{max-width:200px;max-height:110px;border-radius:10px;display:block}
.drop-overlay{position:fixed;inset:0;background:rgba(0,122,255,0.14);backdrop-filter:blur(22px) saturate(180%);-webkit-backdrop-filter:blur(22px) saturate(180%);display:none;align-items:center;justify-content:center;z-index:50;pointer-events:none}
.drop-overlay.show{display:flex}
.drop-box{background:var(--glass-hover);border:1.5px solid var(--glass-rim);border-radius:20px;padding:24px 36px;font-size:15px;font-weight:600;color:var(--accent);box-shadow:0 16px 40px rgba(0,0,0,0.16)}
.toast{position:fixed;left:50%;bottom:18px;transform:translateX(-50%) translateY(8px);background:var(--text);color:var(--bg);font-size:12px;font-weight:500;padding:7px 15px;border-radius:999px;opacity:0;pointer-events:none;transition:opacity 180ms var(--ease-out),transform 180ms var(--ease-out);z-index:60}
.toast.show{opacity:0.94;transform:translateX(-50%) translateY(0)}
@media(prefers-reduced-motion:reduce){*{animation:none!important;transition:none!important}.card::before{display:none}}
</style></head><body>
<div id="dropOverlay" class="drop-overlay"><div class="drop-box">松手即发送到在线手机与平板</div></div>
<div id="toast" class="toast"></div>
<input id="sendFileInput" type="file" multiple style="display:none" onchange="sendSelectedFiles(this.files)">

<div class="wrap">
  <div class="topbar">
    <div class="status-wrap">
      <svg class="brand-mark" viewBox="0 0 64 64" aria-hidden="true">
        <defs>
          <linearGradient id="cbG" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#0EA5E9"/><stop offset="0.52" stop-color="#0A84FF"/><stop offset="1" stop-color="#5E5CE6"/></linearGradient>
          <linearGradient id="cbGl" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="#fff" stop-opacity="0.48"/><stop offset="1" stop-color="#fff" stop-opacity="0"/></linearGradient>
        </defs>
        <rect x="1" y="1" width="62" height="62" rx="18" fill="url(#cbG)" stroke="rgba(255,255,255,0.46)" stroke-width="1.5"/>
        <rect x="5" y="4" width="54" height="29" rx="12" fill="url(#cbGl)"/>
        <path d="M16 28 Q32 14.5 47.2 26.8 M40.8 21.6 L48 26.8 L40.8 31.4 M48 37.2 Q32 50 16.8 38.4 M23.2 33.8 L16 38.4 L23.2 43.5" fill="none" stroke="#fff" stroke-width="4.4" stroke-linecap="round" stroke-linejoin="round"/>
        <circle cx="32" cy="32.6" r="3" fill="rgba(255,255,255,0.94)"/>
      </svg>
      <div style="min-width:0">
        <div class="st-head"><span id="dot" class="dot"></span><div id="st" class="st-title">正在连接…</div></div>
        <div id="net" class="st-sub"></div>
      </div>
    </div>
    <div class="actions">
      <button id="btnTheme" onclick="toggleTheme()" title="切换白天/黑夜模式">夜间</button>
      <button class="teal" onclick="document.getElementById('sendFileInput').click()">发文件</button>
      <button id="btnPause" onclick="togglePause()">暂停</button>
      <button class="primary" onclick="togglePair()">配对</button>
    </div>
  </div>

  <div id="pairCard" class="card pair-card">
    <div class="row">
      <div>
        <div style="font-size:15px;font-weight:600">配对安卓设备</div>
        <div class="code" id="pCode">------</div>
        <div class="muted" id="pHint"></div>
        <div id="devList" class="dev-strip"></div>
      </div>
      <img id="qr" width="144" height="144" style="border-radius:10px;background:#fff;padding:6px">
    </div>
  </div>

  <div>
    <div class="sec-head">
      <span class="sec-title">文件传输</span>
      <button class="ghost" onclick="openDir()">打开下载目录</button>
    </div>
    <div class="card">
      <div id="files" class="list"></div>
    </div>
  </div>

  <div>
    <div class="sec-head">
      <span id="histTitle" class="sec-title">剪贴板历史</span>
      <button class="ghost danger" onclick="clearHist()">清空</button>
    </div>
    <div class="search-bar" style="margin-bottom:10px">
      <input id="q" class="search" placeholder="搜索剪贴板（Ctrl+K）" oninput="onSearchInput()">
      <div id="typeSeg" class="seg">
        <div id="segThumb" class="seg-thumb"></div>
        <button id="t_all" class="active" data-seg="all">全部</button>
        <button id="t_text" data-seg="text">文字</button>
        <button id="t_image" data-seg="image">图片</button>
      </div>
    </div>
    <div class="card">
      <div id="hist" class="list"></div>
      <div id="moreWrap" style="margin-top:10px;text-align:center;display:none">
        <button class="ghost" onclick="loadMore()">加载更多</button>
      </div>
    </div>
  </div>
</div>

<script>
let curType='all',curLimit=50,searchTimer=null,pairingOpen=false,toastTimer=null,dragDepth=0;
function applyTheme(mode){
  const isDark=(mode==='dark');
  document.documentElement.setAttribute('data-theme',isDark?'dark':'light');
  const b=document.getElementById('btnTheme');
  if(b)b.textContent=isDark?'日间':'夜间';
  try{localStorage.setItem('cb_theme',isDark?'dark':'light');}catch(_){}
  try{if(window.chrome&&window.chrome.webview)window.chrome.webview.postMessage('theme:'+(isDark?'dark':'light'));}catch(_){}
}
function toggleTheme(){
  const cur=document.documentElement.getAttribute('data-theme')==='dark'?'dark':'light';
  applyTheme(cur==='dark'?'light':'dark');
}
(function initTheme(){
  let saved='';
  try{saved=localStorage.getItem('cb_theme')||'';}catch(_){}
  if(saved==='dark'||saved==='light'){applyTheme(saved);}
  else{applyTheme(window.matchMedia&&window.matchMedia('(prefers-color-scheme:dark)').matches?'dark':'light');}
})();
function showToast(msg){const t=document.getElementById('toast');t.textContent=msg;t.classList.add('show');clearTimeout(toastTimer);toastTimer=setTimeout(()=>t.classList.remove('show'),2200);}
function onSearchInput(){clearTimeout(searchTimer);searchTimer=setTimeout(()=>{curLimit=50;loadHistory();},150);}
function setType(t,skipAnim){
  curType=t;curLimit=50;
  ['all','text','image'].forEach(k=>document.getElementById('t_'+k).classList.toggle('active',k===t));
  snapSegThumb(t,skipAnim);
  loadHistory();
}
const SEG_KEYS=['all','text','image'];
let segDrag={active:false,pointerId:-1,startX:0,baseTx:0,curTx:0,lastX:0,lastT:0,moved:false,hoverIdx:0};
function getSegMetrics(){
  const seg=document.getElementById('typeSeg');
  const btns=SEG_KEYS.map(k=>document.getElementById('t_'+k));
  const segRect=seg.getBoundingClientRect();
  return {seg,btns,segRect,pad:3};
}
function snapSegThumb(typeKey,skipFlash){
  const thumb=document.getElementById('segThumb');
  const idx=Math.max(0,SEG_KEYS.indexOf(typeKey));
  const {btns,segRect,pad}=getSegMetrics();
  const r=btns[idx].getBoundingClientRect();
  const tx=r.left-segRect.left-pad;
  thumb.style.width=r.width+'px';
  thumb.style.setProperty('--tx',tx+'px');
  thumb.style.setProperty('--sx','1');
  thumb.style.setProperty('--sy','1');
  thumb.style.setProperty('--tilt','0deg');
  thumb.style.setProperty('--caustic-x','0%');
  if(!skipFlash){
    thumb.style.setProperty('--energy','0.85');
    thumb.style.setProperty('--refract',((idx-1)*24)+'%');
    setTimeout(()=>{thumb.style.setProperty('--energy','0');thumb.style.setProperty('--refract','0%');},260);
  }else{
    thumb.style.setProperty('--energy','0');
    thumb.style.setProperty('--refract','0%');
  }
}
(function initLiquidSeg(){
  const seg=document.getElementById('typeSeg');
  const thumb=document.getElementById('segThumb');
  seg.addEventListener('pointerdown',e=>{
    if(e.button!==0)return;
    const {btns,segRect,pad}=getSegMetrics();
    const curIdx=Math.max(0,SEG_KEYS.indexOf(curType));
    const r=btns[curIdx].getBoundingClientRect();
    segDrag={active:true,pointerId:e.pointerId,startX:e.clientX,baseTx:r.left-segRect.left-pad,curTx:r.left-segRect.left-pad,lastX:e.clientX,lastT:performance.now(),moved:false,hoverIdx:curIdx};
    seg.setPointerCapture(e.pointerId);
    seg.classList.add('dragging');
    thumb.style.setProperty('--sx','1.05');
    thumb.style.setProperty('--sy','1.08');
    thumb.style.setProperty('--energy','0.55');
  });
  seg.addEventListener('pointermove',e=>{
    if(!segDrag.active||e.pointerId!==segDrag.pointerId)return;
    const dx=e.clientX-segDrag.startX;
    if(Math.abs(dx)>3)segDrag.moved=true;
    const {btns,segRect,pad}=getSegMetrics();
    const minTx=0;
    const lastR=btns[btns.length-1].getBoundingClientRect();
    const curR=btns[segDrag.hoverIdx].getBoundingClientRect();
    const maxTx=Math.max(0,lastR.right-segRect.left-pad-curR.width);
    let rawTx=segDrag.baseTx+dx;
    if(rawTx<minTx)rawTx=minTx+(rawTx-minTx)*0.22;
    else if(rawTx>maxTx)rawTx=maxTx+(rawTx-maxTx)*0.22;
    const now=performance.now();
    const dt=Math.max(8,now-segDrag.lastT);
    const vx=(e.clientX-segDrag.lastX)/dt;
    segDrag.lastX=e.clientX;segDrag.lastT=now;segDrag.curTx=rawTx;
    const speed=Math.min(1.6,Math.abs(vx));
    const sx=(1.04+speed*0.14).toFixed(3);
    const sy=(1.07-speed*0.06).toFixed(3);
    const tilt=Math.max(-22,Math.min(22,vx*16)).toFixed(1)+'deg';
    const refract=Math.max(-42,Math.min(42,vx*36)).toFixed(1)+'%';
    const caustic=Math.max(-35,Math.min(35,vx*28)).toFixed(1)+'%';
    const energy=Math.min(1,0.45+speed*0.65).toFixed(2);
    thumb.style.setProperty('--tx',rawTx.toFixed(1)+'px');
    thumb.style.setProperty('--sx',sx);
    thumb.style.setProperty('--sy',sy);
    thumb.style.setProperty('--tilt',tilt);
    thumb.style.setProperty('--refract',refract);
    thumb.style.setProperty('--caustic-x',caustic);
    thumb.style.setProperty('--energy',energy);
    const centerX=segRect.left+pad+rawTx+curR.width/2;
    let best=0,bestDist=1e9;
    btns.forEach((b,i)=>{const br=b.getBoundingClientRect();const d=Math.abs(centerX-(br.left+br.width/2));if(d<bestDist){bestDist=d;best=i;}});
    if(best!==segDrag.hoverIdx){
      segDrag.hoverIdx=best;
      thumb.style.width=btns[best].getBoundingClientRect().width+'px';
      SEG_KEYS.forEach((k,i)=>btns[i].classList.toggle('active',i===best));
    }
  });
  function endSegDrag(e){
    if(!segDrag.active)return;
    segDrag.active=false;
    seg.classList.remove('dragging');
    try{seg.releasePointerCapture(e.pointerId);}catch(_){}
    let targetKey=SEG_KEYS[segDrag.hoverIdx];
    if(!segDrag.moved){
      const btn=document.elementFromPoint(e.clientX,e.clientY)?.closest('button[data-seg]');
      if(btn)targetKey=btn.getAttribute('data-seg');
    }
    setType(targetKey,false);
  }
  seg.addEventListener('pointerup',endSegDrag);
  seg.addEventListener('pointercancel',endSegDrag);
  window.addEventListener('resize',()=>snapSegThumb(curType,true));
  requestAnimationFrame(()=>snapSegThumb(curType,true));
})();
function loadMore(){curLimit+=50;loadHistory();}
function fmtSize(n){if(n>=1073741824)return(n/1073741824).toFixed(2)+' GB';if(n>=1048576)return(n/1048576).toFixed(2)+' MB';if(n>=1024)return(n/1024).toFixed(1)+' KB';return n+' B';}
function esc(s){return(s||'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));}

async function loadHistory(){
  const q=document.getElementById('q').value.trim();
  const data=await(await fetch('/api/history?q='+encodeURIComponent(q)+'&type='+encodeURIComponent(curType)+'&limit='+curLimit)).json();
  const list=data.items||[];
  document.getElementById('histTitle').textContent='剪贴板历史 · '+data.all_count+(q?'（匹配 '+data.total+'）':'');
  const h=document.getElementById('hist');
  if(!list.length){h.innerHTML='<div class="muted">'+(q?'未找到匹配记录':'暂无记录，复制文字或截图自动同步')+'</div>';document.getElementById('moreWrap').style.display='none';return;}
  h.innerHTML=list.map(it=>'<div class="item"><div style="flex:1;min-width:0">'+(it.has_image?'<img src="/api/history/image?id='+encodeURIComponent(it.id)+'">':'<pre>'+esc(it.text)+'</pre>')+'<div class="muted" style="margin-top:4px">'+new Date(it.timestamp*1000).toLocaleTimeString([],{hour:'2-digit',minute:'2-digit'})+' · '+esc(it.origin)+'</div></div><button data-copy-id="'+esc(it.id)+'">复制</button></div>').join('');
  document.getElementById('moreWrap').style.display=(data.total>list.length)?'block':'none';
}

async function loadFiles(){
  const data=await(await fetch('/api/files')).json();
  const list=data.files||[];
  const el=document.getElementById('files');
  if(!list.length){el.innerHTML='<div class="muted">将电脑文件拖入此窗口即可发给手机；手机分享的文件自动存入下载目录</div>';return;}
  el.innerHTML=list.slice(0,4).map(f=>'<div class="item"><div style="flex:1;min-width:0"><div style="font-size:13px;font-weight:600;white-space:nowrap;overflow:hidden;text-overflow:ellipsis">'+esc(f.name)+'</div><div class="muted" style="margin-top:2px">'+fmtSize(f.size)+' · '+esc(f.from_device)+'</div></div><button data-open-file="'+esc(f.id)+'">定位</button></div>').join('');
}

async function refresh(){
  const s=await(await fetch('/api/status')).json();
  const dot=document.getElementById('dot'),st=document.getElementById('st'),net=document.getElementById('net');
  if(s.paused){dot.className='dot paused';st.textContent='同步已暂停';}
  else if(s.connected_peers&&s.connected_peers.length){dot.className='dot on';st.textContent='已连接 · '+s.connected_peers.join('、');}
  else{dot.className='dot';st.textContent='等待安卓设备连入 WiFi';}
  net.textContent=s.lan_ip+':'+s.ws_port+(s.paired_devices.length?' · 已绑 '+s.paired_devices.length+' 台设备':'');
  document.getElementById('btnPause').textContent=s.paused?'恢复':'暂停';
  pairingOpen=!!s.pairing_active;
  const pc=document.getElementById('pairCard');
  pc.classList.toggle('open',pairingOpen);
  if(pairingOpen){
    document.getElementById('pCode').textContent=s.pair_code;
    document.getElementById('pHint').textContent='指纹 '+s.cert_fp_short+' · 剩余 '+s.pair_expires_in+' 秒';
    document.getElementById('qr').src='/api/pair/qr?ts='+Math.floor(Date.now()/5000);
    const pl=s.paired_list||[];
    document.getElementById('devList').innerHTML=pl.map(d=>'<button class="dev-pill" data-revoke-id="'+esc(d.id)+'">解除 '+esc(d.name)+'</button>').join('');
  }
  await Promise.all([loadHistory(),loadFiles()]);
}

document.addEventListener('click',e=>{
  const b=e.target.closest('button[data-copy-id]');if(b){reCopy(b.getAttribute('data-copy-id'),b);return;}
  const f=e.target.closest('button[data-open-file]');if(f){openFile(f.getAttribute('data-open-file'));return;}
  const r=e.target.closest('button[data-revoke-id]');if(r){revokeDev(r.getAttribute('data-revoke-id'));}
});
document.addEventListener('keydown',e=>{
  if((e.ctrlKey&&e.key.toLowerCase()==='k')||(e.key==='/'&&document.activeElement.tagName!=='INPUT')){
    e.preventDefault();document.getElementById('q').focus();
  }
});

async function togglePair(){
  await fetch(pairingOpen?'/api/pair/stop':'/api/pair/start',{method:'POST'});
  refresh();
}
async function togglePause(){await fetch('/api/pause',{method:'POST'});refresh();}
async function reCopy(id,btn){
  await fetch('/api/history/copy?id='+encodeURIComponent(id),{method:'POST'});
  if(btn){btn.textContent='已复制';btn.classList.add('copied');setTimeout(()=>{btn.textContent='复制';btn.classList.remove('copied');},1100);}
}
async function openFile(id){await fetch('/api/files/open?id='+encodeURIComponent(id),{method:'POST'});}
async function openDir(){await fetch('/api/files/open?dir=1',{method:'POST'});}
async function revokeDev(id){if(confirm('解除该设备并立即断开连接？')){await fetch('/api/devices/revoke?id='+encodeURIComponent(id),{method:'POST'});refresh();}}
async function clearHist(){if(confirm('清空本机全部剪贴板历史？')){await fetch('/api/history/clear',{method:'POST'});refresh();}}

async function sendSelectedFiles(fileList){
  if(!fileList||!fileList.length)return;
  for(let i=0;i<fileList.length;i++){
    const f=fileList[i];
    showToast('正在发送 ('+(i+1)+'/'+fileList.length+') '+f.name);
    const resp=await fetch('/api/files/send?name='+encodeURIComponent(f.name),{method:'POST',headers:{'X-File-Name':encodeURIComponent(f.name)},body:f});
    if(!resp.ok){showToast('发送失败：'+(await resp.text()));return;}
  }
  showToast('已发送 '+fileList.length+' 个文件到手机 Downloads/ClipBridge');
  document.getElementById('sendFileInput').value='';
}

window.addEventListener('dragenter',e=>{e.preventDefault();dragDepth++;document.getElementById('dropOverlay').classList.add('show');});
window.addEventListener('dragover',e=>{e.preventDefault();});
window.addEventListener('dragleave',()=>{dragDepth=Math.max(0,dragDepth-1);if(dragDepth===0)document.getElementById('dropOverlay').classList.remove('show');});
window.addEventListener('drop',e=>{e.preventDefault();dragDepth=0;document.getElementById('dropOverlay').classList.remove('show');if(e.dataTransfer&&e.dataTransfer.files&&e.dataTransfer.files.length){sendSelectedFiles(e.dataTransfer.files);}});
document.addEventListener('pointermove',e=>{
  const c=e.target.closest('.card');
  if(!c)return;
  const r=c.getBoundingClientRect();
  c.style.setProperty('--gx',(e.clientX-r.left)+'px');
  c.style.setProperty('--gy',(e.clientY-r.top)+'px');
},{passive:true});

refresh();setInterval(refresh,3000);
</script></body></html>`
