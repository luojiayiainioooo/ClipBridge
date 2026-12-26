package discovery

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"clipbridge/internal/auth"
	"clipbridge/internal/config"
)

const (
	// UDPPort is the fixed discovery UDP port.
	UDPPort = 28473

	mdnsAddr    = "224.0.0.251:5353"
	mdnsService = "_clipbridge._tcp.local"
	mdnsTTL     = 120

	maxUDPPacketBytes = 1024
	udpMagic          = "CLIPBRIDGE_V1"
)

var (
	mdnsQuickNeedle = []byte("clipbridge")
	lanIPCacheMu    sync.Mutex
	lanIPCacheVal   string
	lanIPCacheAt    time.Time
)

func containsASCIICaseInsensitive(haystack, lowerNeedle []byte) bool {
	n := len(lowerNeedle)
	if n == 0 || len(haystack) < n {
		return false
	}
	limit := len(haystack) - n
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < n; j++ {
			b := haystack[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

type udpRequest struct {
	Magic        string `json:"magic"`
	Type         string `json:"type"`
	DeviceIDHash string `json:"device_id_hash"`
	Nonce        string `json:"nonce"`
}

type udpResponse struct {
	Magic   string `json:"magic"`
	Type    string `json:"type"`
	PCName  string `json:"pc_name"`
	WSPort  int    `json:"ws_port"`
	CertFP  string `json:"cert_fp"`
	Nonce   string `json:"nonce"`
	Pairing bool   `json:"pairing"`
}

// Service implements UDP discovery and best-effort mDNS announcing.
type Service struct {
	cfg     *config.Store
	authMgr *auth.Manager
	certFP  string

	mu       sync.Mutex
	udpConn  *net.UDPConn
	mdnsConn *net.UDPConn
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// NewService creates a new discovery Service.
func NewService(cfg *config.Store, authMgr *auth.Manager, certFP string) *Service {
	return &Service{
		cfg:     cfg,
		authMgr: authMgr,
		certFP:  certFP,
	}
}

// GetPreferredLANIP returns the preferred LAN IPv4 address of this machine.
// 内置 10 秒缓存，避免局域网发现与状态查询重复枚举全机网卡。
func GetPreferredLANIP() string {
	lanIPCacheMu.Lock()
	if lanIPCacheVal != "" && time.Since(lanIPCacheAt) < 10*time.Second {
		v := lanIPCacheVal
		lanIPCacheMu.Unlock()
		return v
	}
	lanIPCacheMu.Unlock()

	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	bestIP := ""
	bestScore := 0
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isVirtualIfaceName(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			ip4 := ip.To4()
			if ip4 == nil {
				continue
			}
			if ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsUnspecified() {
				continue
			}
			score := privateScore(ip4)
			if score > bestScore {
				bestScore = score
				bestIP = ip4.String()
			}
		}
	}
	if bestIP == "" {
		bestIP = "127.0.0.1"
	}
	lanIPCacheMu.Lock()
	lanIPCacheVal = bestIP
	lanIPCacheAt = time.Now()
	lanIPCacheMu.Unlock()
	return bestIP
}

// Start launches the UDP listener and the best-effort mDNS responder.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return errors.New("discovery: service already started")
	}
	localCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel

	udpAddr := &net.UDPAddr{IP: net.IPv4zero, Port: UDPPort}
	udpConn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		cancel()
		s.cancel = nil
		return err
	}
	s.udpConn = udpConn
	s.wg.Add(1)
	go s.udpLoop(localCtx, udpConn)

	// mDNS responder is best-effort: ignore bind errors.
	if mdnsConn, err := listenMDNS(); err == nil && mdnsConn != nil {
		s.mdnsConn = mdnsConn
		s.wg.Add(1)
		go s.mdnsLoop(localCtx, mdnsConn)
	}

	return nil
}

// Stop tears down the UDP listener and mDNS responder.
func (s *Service) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.udpConn = nil
	s.mdnsConn = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *Service) udpLoop(ctx context.Context, conn *net.UDPConn) {
	defer s.wg.Done()
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	buf := make([]byte, maxUDPPacketBytes)
	sem := make(chan struct{}, 32)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if n <= 0 || n > maxUDPPacketBytes || addr == nil {
			continue
		}
		select {
		case sem <- struct{}{}:
			packet := make([]byte, n)
			copy(packet, buf[:n])
			go func() {
				defer func() { <-sem }()
				s.handleUDPPacket(conn, packet, addr)
			}()
		default:
			// Drop excess UDP flood packets when worker pool is saturated.
		}
	}
}

func (s *Service) handleUDPPacket(conn *net.UDPConn, packet []byte, addr *net.UDPAddr) {
	var req udpRequest
	if err := json.Unmarshal(packet, &req); err != nil {
		return
	}
	if req.Magic != udpMagic || req.Type != "discover" {
		return
	}
	if req.DeviceIDHash == "" {
		return
	}

	pairing := false
	if s.authMgr != nil {
		pairing = s.authMgr.IsPairingActive()
	}

	allowed := pairing
	if !allowed && s.cfg != nil {
		if _, ok := s.cfg.FindDeviceByIDHash(req.DeviceIDHash); ok {
			allowed = true
		}
	}
	if !allowed {
		return
	}

	if s.cfg == nil {
		return
	}
	c := s.cfg.Get()

	resp := udpResponse{
		Magic:   udpMagic,
		Type:    "announce",
		PCName:  c.PCName,
		WSPort:  c.WSPort,
		CertFP:  s.certFP,
		Nonce:   req.Nonce,
		Pairing: pairing,
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return
	}
	_, _ = conn.WriteToUDP(out, addr)
}

func listenMDNS() (*net.UDPConn, error) {
	group, err := net.ResolveUDPAddr("udp4", mdnsAddr)
	if err != nil {
		return nil, err
	}
	iface := pickMulticastInterface()
	conn, err := net.ListenMulticastUDP("udp4", iface, group)
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadBuffer(64 * 1024)
	return conn, nil
}

func pickMulticastInterface() *net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var fallback *net.Interface
	for i := range ifaces {
		iface := &ifaces[i]
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		if isVirtualIfaceName(iface.Name) {
			continue
		}
		if hasRFC1918Addr(iface) {
			return iface
		}
		if fallback == nil {
			fallback = iface
		}
	}
	return fallback
}

func hasRFC1918Addr(iface *net.Interface) bool {
	addrs, err := iface.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		if privateScore(ip4) > 0 {
			return true
		}
	}
	return false
}

func (s *Service) mdnsLoop(ctx context.Context, conn *net.UDPConn) {
	defer s.wg.Done()
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	group, err := net.ResolveUDPAddr("udp4", mdnsAddr)
	if err != nil {
		return
	}
	buf := make([]byte, 4096)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if n < 12 {
			continue
		}
		// 零分配快速预过滤：仅处理 DNS 查询包且负载中包含 "clipbridge" 特征字的报文，
		// 直接丢弃局域网内 99.9% 的无关 mDNS 广播，避免开协程与枚举网卡带来的 CPU 消耗。
		flags := binary.BigEndian.Uint16(buf[2:4])
		if flags&0x8000 != 0 {
			continue
		}
		if !containsASCIICaseInsensitive(buf[12:n], mdnsQuickNeedle) {
			continue
		}
		packet := make([]byte, n)
		copy(packet, buf[:n])
		go s.handleMDNSQuery(conn, group, packet)
	}
}

func (s *Service) handleMDNSQuery(conn *net.UDPConn, group *net.UDPAddr, packet []byte) {
	if len(packet) < 12 {
		return
	}
	flags := binary.BigEndian.Uint16(packet[2:4])
	if flags&0x8000 != 0 {
		return
	}
	if s.cfg == nil {
		return
	}
	// Fail-Closed: 仅在配对窗口开启或已有已配对设备时响应 mDNS，未配对且非配对态保持静默
	c := s.cfg.Get()
	pairingActive := s.authMgr != nil && s.authMgr.IsPairingActive()
	if !pairingActive && len(c.PairedDevices) == 0 {
		return
	}
	ip := net.ParseIP(GetPreferredLANIP())
	if ip == nil {
		return
	}
	resp := buildMDNSResponse(packet, ip, c.PCName, c.WSPort, s.certFP)
	if resp == nil {
		return
	}
	_, _ = conn.WriteToUDP(resp, group)
}

// ---- DNS / mDNS encoding helpers ----

type dnsQuestion struct {
	Name  string
	Type  uint16
	Class uint16
}

func parseQuestion(b []byte, off int) (dnsQuestion, int, bool) {
	name, next, ok := parseName(b, off)
	if !ok {
		return dnsQuestion{}, 0, false
	}
	if next+4 > len(b) {
		return dnsQuestion{}, 0, false
	}
	q := dnsQuestion{
		Name:  name,
		Type:  binary.BigEndian.Uint16(b[next : next+2]),
		Class: binary.BigEndian.Uint16(b[next+2 : next+4]),
	}
	return q, next + 4, true
}

func parseName(b []byte, off int) (string, int, bool) {
	return parseNameDepth(b, off, 0, make(map[int]struct{}))
}

func parseNameDepth(b []byte, off int, depth int, visited map[int]struct{}) (string, int, bool) {
	if depth > 16 {
		return "", 0, false
	}
	var parts []string
	totalLen := 0
	for {
		if off >= len(b) || totalLen > 255 {
			return "", 0, false
		}
		if _, seen := visited[off]; seen {
			return "", 0, false
		}
		visited[off] = struct{}{}
		l := int(b[off])
		if l == 0 {
			off++
			break
		}
		if l&0xC0 == 0xC0 {
			if off+1 >= len(b) {
				return "", 0, false
			}
			ptr := int(binary.BigEndian.Uint16(b[off:off+2]) & 0x3FFF)
			if ptr >= len(b) || ptr == off {
				return "", 0, false
			}
			rest, _, ok := parseNameDepth(b, ptr, depth+1, visited)
			if !ok {
				return "", 0, false
			}
			if rest != "" {
				parts = append(parts, rest)
			}
			name := strings.ToLower(strings.Join(parts, "."))
			if len(name) > 255 {
				return "", 0, false
			}
			return name, off + 2, true
		}
		if l > 63 || off+1+l > len(b) {
			return "", 0, false
		}
		parts = append(parts, string(b[off+1:off+1+l]))
		totalLen += l + 1
		off += 1 + l
	}
	return strings.ToLower(strings.Join(parts, ".")), off, true
}

func encodeName(name string) []byte {
	name = strings.TrimSuffix(name, ".")
	if name == "" {
		return []byte{0}
	}
	var out []byte
	for _, label := range strings.Split(name, ".") {
		if label == "" {
			continue
		}
		if len(label) > 63 {
			label = label[:63]
		}
		out = append(out, byte(len(label)))
		out = append(out, []byte(label)...)
	}
	out = append(out, 0)
	return out
}

func appendU16(b []byte, v uint16) []byte {
	return append(b, byte(v>>8), byte(v))
}

func appendU32(b []byte, v uint32) []byte {
	return append(b, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

func encodeRR(name string, rtype uint16, ttl uint32, rdata []byte, cacheFlush bool) []byte {
	class := uint16(1)
	if cacheFlush {
		class |= 0x8000
	}
	out := make([]byte, 0, 64+len(rdata))
	out = append(out, encodeName(name)...)
	out = appendU16(out, rtype)
	out = appendU16(out, class)
	out = appendU32(out, ttl)
	out = appendU16(out, uint16(len(rdata)))
	out = append(out, rdata...)
	return out
}

func buildTXT(pcName, certFP string) []byte {
	var out []byte
	entries := []string{"cert_fp=" + certFP, "pc_name=" + pcName}
	for _, e := range entries {
		if len(e) > 255 {
			e = e[:255]
		}
		out = append(out, byte(len(e)))
		out = append(out, []byte(e)...)
	}
	return out
}

func buildMDNSResponse(query []byte, ip net.IP, pcName string, wsPort int, certFP string) []byte {
	if len(query) < 12 || pcName == "" {
		return nil
	}
	qd := binary.BigEndian.Uint16(query[4:6])
	if qd < 1 {
		return nil
	}
	q, _, ok := parseQuestion(query, 12)
	if !ok {
		return nil
	}
	if q.Name != mdnsService {
		return nil
	}
	if q.Type != 12 && q.Type != 255 { // PTR or ANY
		return nil
	}
	ip4 := ip.To4()
	if ip4 == nil {
		ip4 = net.IPv4(127, 0, 0, 1).To4()
	}

	host := sanitizeHost(pcName) + ".local"
	instance := pcName + "._clipbridge._tcp.local"

	// PTR rdata
	ptrRdata := encodeName(instance)

	// SRV rdata
	srv := make([]byte, 0, 64)
	srv = appendU16(srv, 0) // priority
	srv = appendU16(srv, 0) // weight
	srv = appendU16(srv, uint16(wsPort))
	srv = append(srv, encodeName(host)...)

	// TXT rdata
	txt := buildTXT(pcName, certFP)

	answers := make([][]byte, 0, 4)
	answers = append(answers, encodeRR(mdnsService, 12, mdnsTTL, ptrRdata, false))
	answers = append(answers, encodeRR(instance, 33, mdnsTTL, srv, true))
	answers = append(answers, encodeRR(instance, 16, mdnsTTL, txt, true))
	answers = append(answers, encodeRR(host, 1, mdnsTTL, ip4, true))

	out := make([]byte, 0, 512)
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint16(hdr[0:2], binary.BigEndian.Uint16(query[0:2]))
	binary.BigEndian.PutUint16(hdr[2:4], 0x8400) // QR=1, AA=1
	binary.BigEndian.PutUint16(hdr[4:6], 1)      // QDCOUNT
	binary.BigEndian.PutUint16(hdr[6:8], uint16(len(answers)))
	out = append(out, hdr...)

	// Echo the question.
	out = append(out, encodeName(q.Name)...)
	out = appendU16(out, q.Type)
	out = appendU16(out, q.Class)

	for _, a := range answers {
		out = append(out, a...)
	}
	return out
}

// ---- IP / interface helpers ----

func privateScore(ip4 net.IP) int {
	if ip4[0] == 192 && ip4[1] == 168 {
		return 3
	}
	if ip4[0] == 10 {
		return 2
	}
	if ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 {
		return 1
	}
	return 0
}

func isVirtualIfaceName(name string) bool {
	n := strings.ToLower(name)
	substrings := []string{
		"virtual", "vmware", "vbox", "hyper-v", "vethernet",
		"docker", "veth", "teredo", "isatap", "wireguard", "zerotier",
		"loopback",
	}
	for _, s := range substrings {
		if strings.Contains(n, s) {
			return true
		}
	}
	prefixes := []string{"tun", "tap"}
	for _, p := range prefixes {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

func sanitizeHost(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		res = "clipbridge"
	}
	if len(res) > 63 {
		res = res[:63]
	}
	return strings.ToLower(res)
}
