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
	cfg        *config.Store
	authMgr    *auth.Manager
	hist       *history.Ring
	srv        *server.Server
	onCopyItem func(history.Item)
	token      string
	otkMu      sync.Mutex
	otkMap     map[string]time.Time
	addr       string
	httpSrv    *http.Server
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
	u := fmt.Sprintf("http://%s/?otk=%s", p.addr, p.issueOneTimeKey())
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

const indexHTML = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>ClipBridge</title><style>
:root{--bg:#f2f2f7;--card:#ffffff;--field:#e5e5ea;--text:#000000;--muted:#8e8e93;--border:#e5e5ea;--accent:#007aff;--ok:#34c759;--warn:#ff9500;--danger:#ff3b30}
@media(prefers-color-scheme:dark){:root{--bg:#000000;--card:#1c1c1e;--field:#2c2c2e;--text:#ffffff;--muted:#8e8e93;--border:#38383a}}
*{box-sizing:border-box}body{margin:0;font-family:-apple-system,BlinkMacSystemFont,"SF Pro Text","Segoe UI",sans-serif;background:var(--bg);color:var(--text);padding:28px 20px;-webkit-font-smoothing:antialiased}
.wrap{max-width:720px;margin:0 auto;display:grid;gap:18px}
h1{margin:0 4px 2px;font-size:28px;font-weight:700;letter-spacing:-.02em}
.card{background:var(--card);border-radius:16px;padding:16px 18px}
.row{display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap}
.dot{width:9px;height:9px;border-radius:50%;display:inline-block;margin-right:9px;background:var(--muted)}
.dot.on{background:var(--ok)}.dot.paused{background:var(--warn)}
button{border:none;background:var(--bg);color:var(--accent);padding:8px 14px;border-radius:10px;cursor:pointer;font-size:14px;font-weight:600;transition:transform 90ms ease-out,opacity 90ms ease-out}
button:active{transform:scale(0.97);opacity:.75}
button.primary{background:var(--accent);color:#fff}
button.danger{color:var(--danger)}
.code{font-size:28px;font-weight:700;letter-spacing:6px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;margin:8px 0}
.muted{color:var(--muted);font-size:12px}
.hist{display:grid;gap:0}.item{border-top:1px solid var(--border);padding:12px 2px;display:flex;justify-content:space-between;align-items:flex-start;gap:12px}
.item:first-child{border-top:none;padding-top:4px}
.item pre{margin:0;white-space:pre-wrap;word-break:break-all;font-family:inherit;font-size:15px;line-height:1.45;max-height:110px;overflow:hidden}
.item img{max-width:220px;max-height:120px;border-radius:10px}
input.search{flex:1;min-width:200px;padding:9px 13px;border-radius:10px;border:none;background:var(--field);color:var(--text);font-size:15px;outline:none}
.tabs{display:flex;gap:6px}.tabs button.active{background:var(--accent);color:#fff}
</style></head><body><div class="wrap">
<h1>ClipBridge</h1>
<div class="card"><div class="row"><div><span id="dot" class="dot"></span><strong id="st">加载中…</strong><div class="muted" id="net"></div></div>
<div class="row"><button id="btnPause" onclick="togglePause()">暂停同步</button><button class="primary" onclick="startPair()">开启配对 (120秒)</button></div></div><div id="devList" class="row" style="margin-top:10px;justify-content:flex-start;gap:8px"></div></div>
<div id="pairCard" class="card" style="display:none"><div class="row"><div><strong>配对安卓设备</strong><div class="code" id="pCode">------</div><div class="muted" id="pHint"></div><div style="margin-top:10px"><button onclick="stopPair()">关闭配对窗口</button></div></div><img id="qr" width="180" height="180" style="border-radius:10px;background:#fff;padding:6px"></div></div>
<div id="fileCard" class="card"><div class="row" style="margin-bottom:10px"><div><strong>文件互传（支持拖入文件发给手机）</strong><div class="muted" id="recvDir"></div></div><div class="row"><input id="sendFileInput" type="file" multiple style="display:none" onchange="sendSelectedFiles(this.files)"><button class="primary" onclick="document.getElementById('sendFileInput').click()">发送文件到手机</button><button onclick="openDir()">打开下载目录</button></div></div><div id="sendProgress" class="muted" style="margin-bottom:8px;display:none"></div><div id="files" class="hist"></div></div>
<div class="card"><div class="row" style="margin-bottom:12px"><strong id="histTitle">剪贴板历史（无限制）</strong><button onclick="clearHist()">清空历史</button></div>
<div class="row" style="margin-bottom:12px"><input id="q" class="search" placeholder="搜索历史剪贴板内容或来源设备…" oninput="onSearchInput()"><div class="tabs"><button id="t_all" class="active" onclick="setType('all')">全部</button><button id="t_text" onclick="setType('text')">文字</button><button id="t_image" onclick="setType('image')">图片</button></div></div>
<div id="hist" class="hist"></div><div id="moreWrap" style="margin-top:12px;text-align:center;display:none"><button onclick="loadMore()">加载更多</button></div></div>
</div><script>
let curType='all',curLimit=50,searchTimer=null;
function onSearchInput(){clearTimeout(searchTimer);searchTimer=setTimeout(()=>{curLimit=50;loadHistory();},180);}
function setType(t){curType=t;curLimit=50;['all','text','image'].forEach(k=>document.getElementById('t_'+k).classList.toggle('active',k===t));loadHistory();}
function loadMore(){curLimit+=50;loadHistory();}
function fmtSize(n){if(n>=1073741824)return(n/1073741824).toFixed(2)+' GB';if(n>=1048576)return(n/1048576).toFixed(2)+' MB';if(n>=1024)return(n/1024).toFixed(1)+' KB';return n+' B';}
async function loadHistory(){
  const q=document.getElementById('q').value.trim();
  const data=await (await fetch('/api/history?q='+encodeURIComponent(q)+'&type='+encodeURIComponent(curType)+'&limit='+curLimit)).json();
  const list=data.items||[];
  document.getElementById('histTitle').textContent='剪贴板历史 · 共 '+data.all_count+' 条'+(q?'（匹配 '+data.total+' 条）':'（无限制）');
  const h=document.getElementById('hist');
  if(!list.length){h.innerHTML='<div class="muted">'+(q?'未找到匹配的历史记录。':'暂无同步记录，复制任意文字或截图即可自动同步。')+'</div>';document.getElementById('moreWrap').style.display='none';return;}
  h.innerHTML=list.map(it=>'<div class="item"><div style="flex:1;min-width:0">'+(it.has_image?'<img src="/api/history/image?id='+encodeURIComponent(it.id)+'">':'<pre>'+esc(it.text)+'</pre>')+'<div class="muted" style="margin-top:6px">'+new Date(it.timestamp*1000).toLocaleString()+' · '+esc(it.origin)+'</div></div><button data-copy-id="'+esc(it.id)+'">重新复制</button></div>').join('');
  document.getElementById('moreWrap').style.display=(data.total>list.length)?'block':'none';
}
async function loadFiles(){
  const data=await (await fetch('/api/files')).json();
  document.getElementById('recvDir').textContent='保存位置: '+(data.receive_dir||'下载目录');
  const list=data.files||[];
  const el=document.getElementById('files');
  if(!list.length){el.innerHTML='<div class="muted">在手机任意 App 点「分享 → 发送到电脑 (ClipBridge)」即可秒传到这里。</div>';return;}
  el.innerHTML=list.slice(0,10).map(f=>'<div class="item"><div style="flex:1;min-width:0"><strong>'+esc(f.name)+'</strong><div class="muted" style="margin-top:4px">'+fmtSize(f.size)+' · 来自 '+esc(f.from_device)+' · '+new Date(f.timestamp*1000).toLocaleString()+'</div></div><button data-open-file="'+esc(f.id)+'">定位文件</button></div>').join('');
}
async function refresh(){
  const s=await (await fetch('/api/status')).json();
  const dot=document.getElementById('dot'),st=document.getElementById('st'),net=document.getElementById('net');
  if(s.paused){dot.className='dot paused';st.textContent='同步已暂停';}
  else if(s.connected_peers&&s.connected_peers.length){dot.className='dot on';st.textContent='已连接: '+s.connected_peers.join(', ');}
  else{dot.className='dot';st.textContent='等待安卓设备连入 WiFi 自动连接…';}
  net.textContent='本机局域网地址: '+s.lan_ip+':'+s.ws_port+' · 已配对设备: '+(s.paired_devices.length?s.paired_devices.join(', '):'无');
  const dl=document.getElementById('devList');
  const pl=s.paired_list||[];
  dl.innerHTML=pl.map(d=>'<button data-revoke-id="'+esc(d.id)+'" title="撤销并立即断开">撤销 '+esc(d.name)+' ✕</button>').join('');
  document.getElementById('btnPause').textContent=s.paused?'恢复同步':'暂停同步';
  const pc=document.getElementById('pairCard');
  if(s.pairing_active){pc.style.display='block';document.getElementById('pCode').textContent=s.pair_code;document.getElementById('pHint').textContent='在手机 ClipBridge 点「自动搜索正在配对的电脑」· 核对安全指纹: '+s.cert_fp_short+' · 剩余 '+s.pair_expires_in+' 秒';document.getElementById('qr').src='/api/pair/qr?ts='+Math.floor(Date.now()/5000);}
  else{pc.style.display='none';}
  await Promise.all([loadHistory(),loadFiles()]);
}
document.addEventListener('click',e=>{
  const b=e.target.closest('button[data-copy-id]');if(b){reCopy(b.getAttribute('data-copy-id'));return;}
  const f=e.target.closest('button[data-open-file]');if(f){openFile(f.getAttribute('data-open-file'));return;}
  const r=e.target.closest('button[data-revoke-id]');if(r){revokeDev(r.getAttribute('data-revoke-id'));}
});
function esc(s){return (s||'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));}
async function startPair(){await fetch('/api/pair/start',{method:'POST'});refresh();}
async function stopPair(){await fetch('/api/pair/stop',{method:'POST'});refresh();}
async function togglePause(){await fetch('/api/pause',{method:'POST'});refresh();}
async function reCopy(id){await fetch('/api/history/copy?id='+encodeURIComponent(id),{method:'POST'});}
async function openFile(id){await fetch('/api/files/open?id='+encodeURIComponent(id),{method:'POST'});}
async function openDir(){await fetch('/api/files/open?dir=1',{method:'POST'});}
async function revokeDev(id){if(confirm('确定撤销该设备并立即断开连接？')){await fetch('/api/devices/revoke?id='+encodeURIComponent(id),{method:'POST'});refresh();}}
async function clearHist(){await fetch('/api/history/clear',{method:'POST'});refresh();}
async function sendSelectedFiles(fileList){
  if(!fileList||!fileList.length)return;
  const sp=document.getElementById('sendProgress');
  sp.style.display='block';
  for(let i=0;i<fileList.length;i++){
    const f=fileList[i];
    sp.textContent='正在发送 ('+(i+1)+'/'+fileList.length+'): '+f.name+' ('+fmtSize(f.size)+')…';
    const resp=await fetch('/api/files/send?name='+encodeURIComponent(f.name),{method:'POST',headers:{'X-File-Name':encodeURIComponent(f.name)},body:f});
    if(!resp.ok){const msg=await resp.text();sp.textContent='发送失败: '+msg;return;}
  }
  sp.textContent='已推送 '+fileList.length+' 个文件到在线手机/平板的 Downloads/ClipBridge/';
  document.getElementById('sendFileInput').value='';
  setTimeout(()=>{sp.style.display='none';},4000);
}
const fc=document.getElementById('fileCard');
fc.addEventListener('dragover',e=>{e.preventDefault();fc.style.outline='2px dashed var(--accent)';});
fc.addEventListener('dragleave',()=>{fc.style.outline='none';});
fc.addEventListener('drop',e=>{e.preventDefault();fc.style.outline='none';if(e.dataTransfer&&e.dataTransfer.files&&e.dataTransfer.files.length){sendSelectedFiles(e.dataTransfer.files);}});
refresh();setInterval(refresh,3000);
</script></body></html>`
