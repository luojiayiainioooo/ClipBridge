//go:build windows

package clipboard

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cfDIB           = 8
	cfUnicodeText   = 13
	wmClipboardUpd  = 0x031D
	wmQuit          = 0x0012
	gmemMoveable    = 0x0002
	hwndMessage     = ^uintptr(2) // (HWND)-3
	maxTextBytes    = 2 * 1024 * 1024
	maxImageBytes   = 15 * 1024 * 1024
	maxDIBBytes     = 96 * 1024 * 1024
	maxPixels       = 16 * 1024 * 1024
	openRetryCount  = 10
	openRetrySleep  = 15 * time.Millisecond
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW             = user32.NewProc("RegisterClassExW")
	procUnregisterClassW             = user32.NewProc("UnregisterClassW")
	procCreateWindowExW              = user32.NewProc("CreateWindowExW")
	procDefWindowProcW               = user32.NewProc("DefWindowProcW")
	procGetMessageW                  = user32.NewProc("GetMessageW")
	procTranslateMessage             = user32.NewProc("TranslateMessage")
	procDispatchMessageW             = user32.NewProc("DispatchMessageW")
	procDestroyWindow                = user32.NewProc("DestroyWindow")
	procPostThreadMessageW           = user32.NewProc("PostThreadMessageW")
	procAddClipboardFormatListener   = user32.NewProc("AddClipboardFormatListener")
	procRemoveClipboardFormatListener = user32.NewProc("RemoveClipboardFormatListener")
	procOpenClipboard                = user32.NewProc("OpenClipboard")
	procCloseClipboard               = user32.NewProc("CloseClipboard")
	procEmptyClipboard               = user32.NewProc("EmptyClipboard")
	procSetClipboardData             = user32.NewProc("SetClipboardData")
	procGetClipboardData             = user32.NewProc("GetClipboardData")
	procIsClipboardFormatAvailable   = user32.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormatW     = user32.NewProc("RegisterClipboardFormatW")
	procGetClipboardSequenceNumber   = user32.NewProc("GetClipboardSequenceNumber")

	procGlobalAlloc     = kernel32.NewProc("GlobalAlloc")
	procGlobalFree      = kernel32.NewProc("GlobalFree")
	procGlobalLock      = kernel32.NewProc("GlobalLock")
	procGlobalUnlock    = kernel32.NewProc("GlobalUnlock")
	procGlobalSize      = kernel32.NewProc("GlobalSize")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procGetCurrentThreadId = kernel32.NewProc("GetCurrentThreadId")
)

var (
	classCounter            uint64
	pngFormatOnce           sync.Once
	registeredPNGFormat     uint32
	errClipboardBusy        = errors.New("clipboard: unable to open clipboard")
	errClipboardEmpty       = errors.New("clipboard: empty data")
	errClipboardAlloc       = errors.New("clipboard: global allocation failed")
	errClipboardLock        = errors.New("clipboard: global lock failed")
	errClipboardSetData     = errors.New("clipboard: SetClipboardData failed")
	errClipboardEmptyFailed = errors.New("clipboard: EmptyClipboard failed")
	errInvalidDIB           = errors.New("clipboard: invalid DIB data")
)

type wndClassEx struct {
	cbSize         uint32
	style          uint32
	lpfnWndProc    uintptr
	cbClsExtra     int32
	cbWndExtra     int32
	hInstance      uintptr
	hIcon          uintptr
	hCursor        uintptr
	hbrBackground  uintptr
	lpszMenuName   uintptr
	lpszClassName  uintptr
	hIconSm        uintptr
}

type winMSG struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	ptX      int32
	ptY      int32
	lPrivate uint32
}

// Event is a clipboard change event.
type Event struct {
	Type     string
	Text     string
	ImagePNG []byte
	Width    int
	Height   int
}

// Monitor watches the Windows clipboard and performs clipboard writes.
type Monitor struct {
	onChange func(Event)

	clipMu  sync.Mutex
	stateMu sync.Mutex

	hwnd    uintptr
	tid     uint32
	quitSet bool

	callback uintptr

	lastSeq uint64
}

// NewMonitor creates a clipboard monitor.
func NewMonitor(onChange func(Event)) *Monitor {
	if onChange == nil {
		onChange = func(Event) {}
	}
	return &Monitor{onChange: onChange}
}

func getPNGFormat() uint32 {
	pngFormatOnce.Do(func() {
		name, err := windows.UTF16PtrFromString("PNG")
		if err != nil {
			return
		}
		r, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(name)))
		runtime.KeepAlive(name)
		registeredPNGFormat = uint32(r)
	})
	return registeredPNGFormat
}

func (m *Monitor) ownerWindow() uintptr {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.hwnd
}

func (m *Monitor) openClipboard() bool {
	for i := 0; i < openRetryCount; i++ {
		// 始终传 0 (NULL)，由调用方通过 runtime.LockOSThread() 保证与 CloseClipboard 在同一 OS 线程
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			return true
		}
		time.Sleep(openRetrySleep)
	}
	return false
}

func (m *Monitor) wndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	if msg == wmClipboardUpd {
		go m.handleUpdate()
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func (m *Monitor) requestQuit() {
	m.stateMu.Lock()
	tid := m.tid
	if tid == 0 || m.quitSet {
		m.stateMu.Unlock()
		return
	}
	m.quitSet = true
	m.stateMu.Unlock()
	procPostThreadMessageW.Call(uintptr(tid), wmQuit, 0, 0)
}

// Stop requests the monitor message loop to terminate.
func (m *Monitor) Stop() {
	m.requestQuit()
}

// Start creates a hidden message-only window and blocks processing clipboard updates
// until ctx is cancelled or Stop is called.
func (m *Monitor) Start(ctx context.Context) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hinst, _, _ := procGetModuleHandleW.Call(0)
	if hinst == 0 {
		return errors.New("clipboard: GetModuleHandleW failed")
	}

	m.callback = windows.NewCallback(m.wndProc)

	className := fmt.Sprintf("ClipBridgeClipboardMonitor_%d_%d", os.Getpid(), atomic.AddUint64(&classCounter, 1))
	classPtr, err := windows.UTF16PtrFromString(className)
	if err != nil {
		return err
	}

	wc := &wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   m.callback,
		hInstance:     hinst,
		lpszClassName: uintptr(unsafe.Pointer(classPtr)),
	}

	atom, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(wc)))
	runtime.KeepAlive(wc)
	if atom == 0 {
		return errors.New("clipboard: RegisterClassExW failed")
	}

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classPtr)),
		0,
		0,
		0, 0, 0, 0,
		hwndMessage,
		0,
		hinst,
		0,
	)
	runtime.KeepAlive(classPtr)
	if hwnd == 0 {
		procUnregisterClassW.Call(uintptr(unsafe.Pointer(classPtr)), hinst)
		runtime.KeepAlive(classPtr)
		return errors.New("clipboard: CreateWindowExW failed")
	}

	if r, _, _ := procAddClipboardFormatListener.Call(hwnd); r == 0 {
		procDestroyWindow.Call(hwnd)
		procUnregisterClassW.Call(uintptr(unsafe.Pointer(classPtr)), hinst)
		runtime.KeepAlive(classPtr)
		return errors.New("clipboard: AddClipboardFormatListener failed")
	}

	curTID, _, _ := procGetCurrentThreadId.Call()

	m.stateMu.Lock()
	m.hwnd = hwnd
	m.tid = uint32(curTID)
	m.quitSet = false
	m.stateMu.Unlock()

	done := make(chan struct{})
	if ctx != nil {
		go func() {
			select {
			case <-ctx.Done():
				m.requestQuit()
			case <-done:
			}
		}()
	}

	var msg winMSG
	for {
		msg = winMSG{}
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			runtime.KeepAlive(&msg)
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		runtime.KeepAlive(&msg)
	}

	m.stateMu.Lock()
	m.tid = 0
	m.hwnd = 0
	m.stateMu.Unlock()

	procRemoveClipboardFormatListener.Call(hwnd)
	procDestroyWindow.Call(hwnd)
	procUnregisterClassW.Call(uintptr(unsafe.Pointer(classPtr)), hinst)
	runtime.KeepAlive(classPtr)

	close(done)
	return nil
}

func readGlobalBytes(h uintptr, limit int) ([]byte, bool) {
	if h == 0 {
		return nil, false
	}
	size, _, _ := procGlobalSize.Call(h)
	if size == 0 || size > uintptr(limit) {
		return nil, false
	}
	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		return nil, false
	}
	src := unsafe.Slice((*byte)(unsafe.Pointer(ptr)), int(size))
	out := make([]byte, len(src))
	copy(out, src)
	procGlobalUnlock.Call(h)
	runtime.KeepAlive(src)
	return out, true
}

func readTextHandle(h uintptr) (string, bool) {
	if h == 0 {
		return "", false
	}
	size, _, _ := procGlobalSize.Call(h)
	if size < 2 {
		return "", false
	}
	n := int(size)
	if n > maxTextBytes {
		n = maxTextBytes
	}
	if n%2 != 0 {
		n--
	}
	if n < 2 {
		return "", false
	}

	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		return "", false
	}
	u16 := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), n/2)
	s := windows.UTF16ToString(u16)
	procGlobalUnlock.Call(h)
	runtime.KeepAlive(u16)
	if s == "" {
		return "", false
	}
	return s, true
}

func convertDIBToPNG(data []byte) ([]byte, int, int, error) {
	if len(data) < 40 {
		return nil, 0, 0, errInvalidDIB
	}

	biSize := binary.LittleEndian.Uint32(data[0:4])
	if biSize < 40 || int(biSize) > len(data) {
		return nil, 0, 0, errInvalidDIB
	}

	width32 := int32(binary.LittleEndian.Uint32(data[4:8]))
	height32 := int32(binary.LittleEndian.Uint32(data[8:12]))
	planes := binary.LittleEndian.Uint16(data[12:14])
	bitCount := binary.LittleEndian.Uint16(data[14:16])
	compression := binary.LittleEndian.Uint32(data[16:20])

	if width32 <= 0 || height32 == 0 {
		return nil, 0, 0, errInvalidDIB
	}
	if planes != 1 {
		return nil, 0, 0, errInvalidDIB
	}
	if bitCount != 24 && bitCount != 32 {
		return nil, 0, 0, errInvalidDIB
	}
	if compression != 0 && !(compression == 3 && bitCount == 32) { // BI_RGB or 32-bit BI_BITFIELDS
		return nil, 0, 0, errInvalidDIB
	}

	width := int(width32)
	topDown := height32 < 0
	var height64 int64
	if topDown {
		height64 = -int64(height32)
	} else {
		height64 = int64(height32)
	}
	if height64 <= 0 || height64 > maxPixels {
		return nil, 0, 0, errInvalidDIB
	}
	height := int(height64)

	if int64(width)*int64(height) > maxPixels {
		return nil, 0, 0, errInvalidDIB
	}

	bytesPerPixel := int(bitCount / 8)
	stride64 := (int64(width)*int64(bitCount) + 31) / 32 * 4
	if stride64 <= 0 || stride64 > maxDIBBytes {
		return nil, 0, 0, errInvalidDIB
	}
	stride := int(stride64)
	offset := int(biSize)
	if compression == 3 && biSize == 40 {
		offset += 12 // 3x uint32 RGB bitfield masks follow BITMAPINFOHEADER
	}

	needed := int64(offset) + stride64*int64(height)
	if needed <= 0 || needed > int64(len(data)) {
		return nil, 0, 0, errInvalidDIB
	}

	hasAlpha := false
	if bitCount == 32 {
		for y := 0; y < height && !hasAlpha; y++ {
			row := offset + y*stride
			for x := 0; x < width; x++ {
				if data[row+x*4+3] != 0 {
					hasAlpha = true
					break
				}
			}
		}
	}

	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		srcY := y
		if !topDown {
			srcY = height - 1 - y
		}
		rowStart := offset + srcY*stride
		dstStart := y * img.Stride
		for x := 0; x < width; x++ {
			si := rowStart + x*bytesPerPixel
			di := dstStart + x*4

			img.Pix[di] = data[si+2]   // R
			img.Pix[di+1] = data[si+1] // G
			img.Pix[di+2] = data[si]   // B

			if bytesPerPixel == 4 && hasAlpha {
				img.Pix[di+3] = data[si+3]
			} else {
				img.Pix[di+3] = 255
			}
		}
	}

	var buf bytes.Buffer
	// 使用 BestSpeed 显著降低截图同步时的 CPU 峰值，局域网内传输无感。
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), width, height, nil
}

func encodeImageToDIB(img image.Image) ([]byte, error) {
	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, errors.New("clipboard: invalid image dimensions")
	}
	if int64(width)*int64(height) > maxPixels {
		return nil, errors.New("clipboard: image too large")
	}

	pixelBytes := int64(width) * int64(height) * 4
	if pixelBytes+40 > maxDIBBytes {
		return nil, errors.New("clipboard: DIB too large")
	}

	out := make([]byte, 40+int(pixelBytes))
	binary.LittleEndian.PutUint32(out[0:4], 40)
	binary.LittleEndian.PutUint32(out[4:8], uint32(width))
	binary.LittleEndian.PutUint32(out[8:12], uint32(height)) // bottom-up
	binary.LittleEndian.PutUint16(out[12:14], 1)
	binary.LittleEndian.PutUint16(out[14:16], 32)
	binary.LittleEndian.PutUint32(out[16:20], 0) // BI_RGB
	binary.LittleEndian.PutUint32(out[20:24], uint32(pixelBytes))

	idx := 40
	switch src := img.(type) {
	case *image.NRGBA:
		for y := height - 1; y >= 0; y-- {
			row := (bounds.Min.Y+y-src.Rect.Min.Y)*src.Stride + (bounds.Min.X-src.Rect.Min.X)*4
			for x := 0; x < width; x++ {
				si := row + x*4
				out[idx] = src.Pix[si+2]
				out[idx+1] = src.Pix[si+1]
				out[idx+2] = src.Pix[si]
				out[idx+3] = src.Pix[si+3]
				idx += 4
			}
		}
	case *image.RGBA:
		for y := height - 1; y >= 0; y-- {
			row := (bounds.Min.Y+y-src.Rect.Min.Y)*src.Stride + (bounds.Min.X-src.Rect.Min.X)*4
			for x := 0; x < width; x++ {
				si := row + x*4
				out[idx] = src.Pix[si+2]
				out[idx+1] = src.Pix[si+1]
				out[idx+2] = src.Pix[si]
				out[idx+3] = src.Pix[si+3]
				idx += 4
			}
		}
	default:
		for y := height - 1; y >= 0; y-- {
			for x := 0; x < width; x++ {
				c := color.NRGBAModel.Convert(img.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
				out[idx] = c.B
				out[idx+1] = c.G
				out[idx+2] = c.R
				out[idx+3] = c.A
				idx += 4
			}
		}
	}
	return out, nil
}

type rawClipSnapshot struct {
	kind string // "png", "dib", "text"
	data []byte
	text string
}

var (
	sensitiveFmtOnce    sync.Once
	fmtExcludeMonitor   uint32
	fmtCanIncludeHist   uint32
	fmtViewerIgnore     uint32
)

func initSensitiveFormats() {
	sensitiveFmtOnce.Do(func() {
		reg := func(name string) uint32 {
			p, err := windows.UTF16PtrFromString(name)
			if err != nil {
				return 0
			}
			r, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(p)))
			runtime.KeepAlive(p)
			return uint32(r)
		}
		fmtExcludeMonitor = reg("ExcludeClipboardContentFromMonitorProcessing")
		fmtCanIncludeHist = reg("CanIncludeInClipboardHistory")
		fmtViewerIgnore = reg("Clipboard Viewer Ignore")
	})
}

func isClipboardSensitiveLocked() bool {
	initSensitiveFormats()
	if fmtExcludeMonitor != 0 {
		if r, _, _ := procIsClipboardFormatAvailable.Call(uintptr(fmtExcludeMonitor)); r != 0 {
			return true
		}
	}
	if fmtViewerIgnore != 0 {
		if r, _, _ := procIsClipboardFormatAvailable.Call(uintptr(fmtViewerIgnore)); r != 0 {
			return true
		}
	}
	if fmtCanIncludeHist != 0 {
		if r, _, _ := procIsClipboardFormatAvailable.Call(uintptr(fmtCanIncludeHist)); r != 0 {
			h, _, _ := procGetClipboardData.Call(uintptr(fmtCanIncludeHist))
			if data, ok := readGlobalBytes(h, 16); ok && len(data) >= 4 {
				val := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16 | uint32(data[3])<<24
				if val == 0 {
					return true
				}
			}
		}
	}
	return false
}

func (m *Monitor) readSnapshotLocked() (rawClipSnapshot, bool) {
	if isClipboardSensitiveLocked() {
		return rawClipSnapshot{}, false
	}
	if pngFmt := getPNGFormat(); pngFmt != 0 {
		if r, _, _ := procIsClipboardFormatAvailable.Call(uintptr(pngFmt)); r != 0 {
			h, _, _ := procGetClipboardData.Call(uintptr(pngFmt))
			if data, ok := readGlobalBytes(h, maxImageBytes); ok && len(data) > 0 {
				return rawClipSnapshot{kind: "png", data: data}, true
			}
		}
	}

	if r, _, _ := procIsClipboardFormatAvailable.Call(cfDIB); r != 0 {
		h, _, _ := procGetClipboardData.Call(cfDIB)
		if data, ok := readGlobalBytes(h, maxDIBBytes); ok && len(data) > 0 {
			return rawClipSnapshot{kind: "dib", data: data}, true
		}
	}

	if r, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); r != 0 {
		h, _, _ := procGetClipboardData.Call(cfUnicodeText)
		if text, ok := readTextHandle(h); ok {
			return rawClipSnapshot{kind: "text", text: text}, true
		}
	}

	return rawClipSnapshot{}, false
}

func (m *Monitor) handleUpdate() {
	var snap rawClipSnapshot
	var ok bool

	// 临界区：严格锁死同一 OS 线程，仅做极速内存拷贝，立即 CloseClipboard 绝不阻塞系统剪贴板
	func() {
		m.clipMu.Lock()
		defer m.clipMu.Unlock()

		seq, _, _ := procGetClipboardSequenceNumber.Call()
		if seq != 0 && uint64(seq) == atomic.LoadUint64(&m.lastSeq) {
			return
		}

		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if !m.openClipboard() {
			return
		}
		defer procCloseClipboard.Call()

		snap, ok = m.readSnapshotLocked()
		atomic.StoreUint64(&m.lastSeq, uint64(seq))
	}()

	if !ok {
		return
	}

	// 在释放系统剪贴板锁之后再做耗时的图片解析/PNG编码
	var ev Event
	switch snap.kind {
	case "png":
		cfg, err := png.DecodeConfig(bytes.NewReader(snap.data))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
			return
		}
		ev = Event{Type: "image", ImagePNG: snap.data, Width: cfg.Width, Height: cfg.Height}
	case "dib":
		pngBytes, width, height, err := convertDIBToPNG(snap.data)
		if err != nil || len(pngBytes) == 0 {
			return
		}
		ev = Event{Type: "image", ImagePNG: pngBytes, Width: width, Height: height}
	case "text":
		ev = Event{Type: "text", Text: snap.text}
	default:
		return
	}

	cb := m.onChange
	if cb != nil {
		go cb(ev)
	}
}

func allocGlobalBytes(data []byte) (uintptr, error) {
	if len(data) == 0 {
		return 0, errClipboardEmpty
	}
	h, _, _ := procGlobalAlloc.Call(gmemMoveable, uintptr(len(data)))
	if h == 0 {
		return 0, errClipboardAlloc
	}
	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		procGlobalFree.Call(h)
		return 0, errClipboardLock
	}
	dst := unsafe.Slice((*byte)(unsafe.Pointer(ptr)), len(data))
	copy(dst, data)
	procGlobalUnlock.Call(h)
	runtime.KeepAlive(data)
	runtime.KeepAlive(dst)
	return h, nil
}

func allocGlobalUint16(data []uint16) (uintptr, error) {
	if len(data) == 0 {
		return 0, errClipboardEmpty
	}
	size := len(data) * 2
	h, _, _ := procGlobalAlloc.Call(gmemMoveable, uintptr(size))
	if h == 0 {
		return 0, errClipboardAlloc
	}
	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		procGlobalFree.Call(h)
		return 0, errClipboardLock
	}
	dst := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), len(data))
	copy(dst, data)
	procGlobalUnlock.Call(h)
	runtime.KeepAlive(data)
	runtime.KeepAlive(dst)
	return h, nil
}

// WriteText writes text to the Windows clipboard as CF_UNICODETEXT.
func (m *Monitor) WriteText(text string) error {
	u16, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}

	m.clipMu.Lock()
	defer m.clipMu.Unlock()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !m.openClipboard() {
		return errClipboardBusy
	}
	defer procCloseClipboard.Call()

	if r, _, _ := procEmptyClipboard.Call(); r == 0 {
		return errClipboardEmptyFailed
	}

	h, err := allocGlobalUint16(u16)
	if err != nil {
		return err
	}

	if r, _, _ := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		procGlobalFree.Call(h)
		return errClipboardSetData
	}
	if seq, _, _ := procGetClipboardSequenceNumber.Call(); seq != 0 {
		atomic.StoreUint64(&m.lastSeq, uint64(seq))
	}
	return nil
}

// WriteImagePNG writes a PNG image to the Windows clipboard as CF_DIB and registered "PNG".
func (m *Monitor) WriteImagePNG(pngData []byte) error {
	if len(pngData) == 0 {
		return errClipboardEmpty
	}

	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return err
	}

	dib, err := encodeImageToDIB(img)
	if err != nil {
		return err
	}

	pngFmt := getPNGFormat()

	m.clipMu.Lock()
	defer m.clipMu.Unlock()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !m.openClipboard() {
		return errClipboardBusy
	}
	defer procCloseClipboard.Call()

	if r, _, _ := procEmptyClipboard.Call(); r == 0 {
		return errClipboardEmptyFailed
	}

	hDIB, err := allocGlobalBytes(dib)
	if err != nil {
		return err
	}
	if r, _, _ := procSetClipboardData.Call(cfDIB, hDIB); r == 0 {
		procGlobalFree.Call(hDIB)
		return errClipboardSetData
	}

	if pngFmt != 0 {
		hPNG, err := allocGlobalBytes(pngData)
		if err != nil {
			return err
		}
		if r, _, _ := procSetClipboardData.Call(uintptr(pngFmt), hPNG); r == 0 {
			procGlobalFree.Call(hPNG)
			return errClipboardSetData
		}
	}

	if seq, _, _ := procGetClipboardSequenceNumber.Call(); seq != 0 {
		atomic.StoreUint64(&m.lastSeq, uint64(seq))
	}
	return nil
}
