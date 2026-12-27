package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	singjson "github.com/sagernet/sing/common/json"
)

// ============================================================
// WinAPI обёртки
// ============================================================

var (
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	uxtheme  = syscall.NewLazyDLL("uxtheme.dll")
	dwmapi   = syscall.NewLazyDLL("dwmapi.dll")

	procCreateSolidBrush   = gdi32.NewProc("CreateSolidBrush")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procFillRect           = user32.NewProc("FillRect")
	procFrameRect          = user32.NewProc("FrameRect")
	procGetWindowTextLen   = user32.NewProc("GetWindowTextLengthW")
	procGetWindowText      = user32.NewProc("GetWindowTextW")
	procDrawText           = user32.NewProc("DrawTextW")
	procSetWindowLongPtr   = user32.NewProc("SetWindowLongPtrW")
	procGetWindowLongPtr   = user32.NewProc("GetWindowLongPtrW")
	procCallWindowProc     = user32.NewProc("CallWindowProcW")
	procDefWindowProc      = user32.NewProc("DefWindowProcW")

	procSetWindowTheme   = uxtheme.NewProc("SetWindowTheme")
	procAllowDark        = uxtheme.NewProc("133")
	procSetPreferredMode = uxtheme.NewProc("135")

	procDwmSetAttr = dwmapi.NewProc("DwmSetWindowAttribute")

	wndProcCallback uintptr

	subMu    sync.Mutex
	oldProcs = map[uintptr]uintptr{}
	roles    = map[uintptr]uintptr{}
)

func init() {
	wndProcCallback = syscall.NewCallback(wndProc)
}

func utf16Ptr(s string) *uint16 {
	u := utf16.Encode([]rune(s))
	u = append(u, 0)
	return &u[0]
}

func callIfExists(proc *syscall.LazyProc, args ...uintptr) uintptr {
	defer func() { _ = recover() }()
	if err := proc.Find(); err != nil {
		return 0
	}
	r, _, _ := proc.Call(args...)
	return r
}

func initDarkMode() {
	callIfExists(procSetPreferredMode, 2)
}

func allowDark(hwnd win.HWND) {
	if hwnd == 0 {
		return
	}
	callIfExists(procAllowDark, uintptr(hwnd), 1)
}

func setTheme(hwnd win.HWND, theme string) {
	if hwnd == 0 {
		return
	}
	defer func() { _ = recover() }()
	if err := procSetWindowTheme.Find(); err != nil {
		return
	}
	if theme == "" {
		empty := utf16Ptr("")
		procSetWindowTheme.Call(uintptr(hwnd), uintptr(unsafe.Pointer(empty)), uintptr(unsafe.Pointer(empty)))
		return
	}
	t := utf16Ptr(theme)
	procSetWindowTheme.Call(uintptr(hwnd), uintptr(unsafe.Pointer(t)), 0)
}

func setTitleBarDark(hwnd win.HWND) {
	if hwnd == 0 {
		return
	}
	defer func() { _ = recover() }()
	if err := procDwmSetAttr.Find(); err != nil {
		return
	}
	dark := int32(1)
	procDwmSetAttr.Call(uintptr(hwnd), 20, uintptr(unsafe.Pointer(&dark)), 4)
	procDwmSetAttr.Call(uintptr(hwnd), 19, uintptr(unsafe.Pointer(&dark)), 4)
}

func createSolidBrush(color uint32) win.HGDIOBJ {
	r, _, _ := procCreateSolidBrush.Call(uintptr(color))
	return win.HGDIOBJ(r)
}

func deleteObject(obj win.HGDIOBJ) {
	procDeleteObject.Call(uintptr(obj))
}

func fillRect(hdc win.HDC, rc *win.RECT, brush win.HGDIOBJ) {
	procFillRect.Call(uintptr(hdc), uintptr(unsafe.Pointer(rc)), uintptr(brush))
}

func frameRect(hdc win.HDC, rc *win.RECT, brush win.HGDIOBJ) {
	procFrameRect.Call(uintptr(hdc), uintptr(unsafe.Pointer(rc)), uintptr(brush))
}

func getWindowTextLength(hwnd win.HWND) int {
	r, _, _ := procGetWindowTextLen.Call(uintptr(hwnd))
	return int(r)
}

func getWindowText(hwnd win.HWND, buf *uint16, maxCount int32) int32 {
	r, _, _ := procGetWindowText.Call(uintptr(hwnd), uintptr(unsafe.Pointer(buf)), uintptr(maxCount))
	return int32(r)
}

func drawText(hdc win.HDC, text *uint16, count int32, rc *win.RECT, format uint32) {
	procDrawText.Call(uintptr(hdc), uintptr(unsafe.Pointer(text)), uintptr(count), uintptr(unsafe.Pointer(rc)), uintptr(format))
}

// Классический сабклассинг через SetWindowLongPtr(GWLP_WNDPROC).
// Работает без comctl32 v6 и без SetWindowSubclass.
func subclass(hwnd win.HWND, role uintptr) {
	if hwnd == 0 {
		return
	}
	h := uintptr(hwnd)

	subMu.Lock()
	if _, exists := oldProcs[h]; exists {
		roles[h] = role
		subMu.Unlock()
		return
	}
	subMu.Unlock()

	if err := procSetWindowLongPtr.Find(); err != nil {
		return
	}

	gwlpWndProc := ^uintptr(3) // GWLP_WNDPROC = -4
	old, _, _ := procGetWindowLongPtr.Call(h, gwlpWndProc)
	if old == 0 {
		return
	}

	subMu.Lock()
	oldProcs[h] = old
	roles[h] = role
	subMu.Unlock()

	procSetWindowLongPtr.Call(h, gwlpWndProc, wndProcCallback)
}

// Все параметры — uintptr (обязательно для syscall.NewCallback).
func wndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	subMu.Lock()
	role := roles[hwnd]
	old := oldProcs[hwnd]
	subMu.Unlock()

	switch role {
	case roleMain:
		if uint32(msg) == wmDrawItem {
			dis := (*drawItemStruct)(unsafe.Pointer(lParam))
			if dis.CtlType == odtButton {
				drawDarkButton(dis)
				return 1
			}
		}
	case roleTable:
		if uint32(msg) == wmEraseBkgnd {
			var rc win.RECT
			win.GetClientRect(win.HWND(hwnd), &rc)
			br := createSolidBrush(uint32(currentTheme.TableBg))
			fillRect(win.HDC(wParam), &rc, br)
			deleteObject(br)
			return 1
		}
	case roleHeader:
		if uint32(msg) == wmEraseBkgnd {
			return 1
		}
		if uint32(msg) == wmPaint {
			paintDarkHeader(win.HWND(hwnd))
			return 0
		}
	}

	if old != 0 {
		r, _, _ := procCallWindowProc.Call(old, hwnd, msg, wParam, lParam)
		return r
	}
	r, _, _ := procDefWindowProc.Call(hwnd, msg, wParam, lParam)
	return r
}

// ---------- Константы WinAPI ----------

const (
	bsOwnerDraw       = 0x0000000B
	odtButton         = 4
	odsSelected       = 0x0001
	odsDisabled       = 0x0004
	wmDrawItem        = 0x002B
	wmEraseBkgnd      = 0x0014
	wmPaint           = 0x000F
	wmGetFont         = 0x0031
	dtCenter          = 0x00000001
	dtVCenter         = 0x00000004
	dtSingleLine      = 0x00000020
	dtLeft            = 0x00000000
	dtNoPrefix        = 0x00000800
	lvmSetBkColor     = 0x1001
	lvmGetHeader      = 0x101F
	lvmGetColWidth    = 0x101D
	lvmSetTextColor   = 0x1024
	lvmSetTextBkColor = 0x1026

	roleMain   = 1
	roleTable  = 2
	roleHeader = 3
)

type drawItemStruct struct {
	CtlType    uint32
	CtlID      uint32
	itemID     uint32
	itemAction uint32
	itemState  uint32
	hwndItem   win.HWND
	hDC        win.HDC
	rcItem     win.RECT
	itemData   uintptr
}

func drawDarkButton(dis *drawItemStruct) {
	defer func() { _ = recover() }()
	bg := uint32(currentTheme.ButtonBg)
	if dis.itemState&odsSelected != 0 {
		bg = uint32(walk.RGB(60, 62, 70))
	} else if dis.itemState&odsDisabled != 0 {
		bg = uint32(walk.RGB(45, 47, 52))
	}

	br := createSolidBrush(bg)
	fillRect(dis.hDC, &dis.rcItem, br)
	deleteObject(br)

	bbr := createSolidBrush(uint32(currentTheme.InputBg))
	frameRect(dis.hDC, &dis.rcItem, bbr)
	deleteObject(bbr)

	n := getWindowTextLength(dis.hwndItem)
	if n > 0 {
		buf := make([]uint16, n+1)
		copied := getWindowText(dis.hwndItem, &buf[0], int32(len(buf)))
		win.SetBkMode(dis.hDC, 1)
		win.SetTextColor(dis.hDC, win.COLORREF(uint32(currentTheme.InputText)))
		rc := dis.rcItem
		drawText(dis.hDC, &buf[0], copied, &rc, dtCenter|dtVCenter|dtSingleLine|dtNoPrefix)
	}
}

func paintDarkHeader(header win.HWND) {
	defer func() { _ = recover() }()
	var ps win.PAINTSTRUCT
	hdc := win.BeginPaint(header, &ps)
	defer win.EndPaint(header, &ps)

	rc := ps.RcPaint
	br := createSolidBrush(uint32(walk.RGB(43, 45, 49)))
	fillRect(hdc, &rc, br)
	deleteObject(br)

	parent := win.GetParent(header)
	w0 := int(win.SendMessage(parent, lvmGetColWidth, 0, 0))
	w1 := int(win.SendMessage(parent, lvmGetColWidth, 1, 0))
	h := int(rc.Bottom - rc.Top)

	hFont := win.HGDIOBJ(win.SendMessage(header, wmGetFont, 0, 0))
	if hFont != 0 {
		old := win.SelectObject(hdc, hFont)
		defer win.SelectObject(hdc, old)
	}

	win.SetBkMode(hdc, 1)
	win.SetTextColor(hdc, win.COLORREF(uint32(currentTheme.InputText)))

	drawCol := func(title string, x, width int) {
		u := utf16.Encode([]rune(title))
		u = append(u, 0)
		r := win.RECT{Left: int32(x + 8), Top: 0, Right: int32(x + width), Bottom: int32(h)}
		drawText(hdc, &u[0], int32(len(u)-1), &r, dtLeft|dtVCenter|dtSingleLine|dtNoPrefix)
	}
	drawCol("Server", 0, w0)
	drawCol("IP", w0, w1)
	drawCol("Ping", w0+w1, int(rc.Right)-w0-w1)

	lineBr := createSolidBrush(uint32(currentTheme.InputBg))
	if w0 > 0 {
		lr := win.RECT{Left: int32(w0), Top: 0, Right: int32(w0 + 1), Bottom: int32(h)}
		fillRect(hdc, &lr, lineBr)
	}
	if w1 > 0 {
		x := w0 + w1
		lr := win.RECT{Left: int32(x), Top: 0, Right: int32(x + 1), Bottom: int32(h)}
		fillRect(hdc, &lr, lineBr)
	}
	brLine := win.RECT{Left: rc.Left, Top: rc.Bottom - 1, Right: rc.Right, Bottom: rc.Bottom}
	fillRect(hdc, &brLine, lineBr)
	deleteObject(lineBr)
}

// ============================================================
// Глобальное состояние
// ============================================================

type SubServer struct {
	Outbound map[string]interface{}
	Tag      string
	Ping     string
}

var (
	vpnMu       sync.Mutex
	vpnCancel   context.CancelFunc
	vpnRunning  bool
	vpnInstance *box.Box
	currentMode string

	logEdit *walk.TextEdit

	uiFont    *walk.Font
	emojiFont *walk.Font

	serversMu  sync.Mutex
	servers    []SubServer
	display    [][3]string
	pingCancel context.CancelFunc

	appIcon *walk.Icon

	urlTestTarget  = "https://www.gstatic.com/generate_204"
	urlTestTimeout = 5 * time.Second
)

// ============================================================
// Discord Dark Theme
// ============================================================

type Theme struct {
	Background walk.Color
	InputBg    walk.Color
	InputText  walk.Color
	ButtonBg   walk.Color
	TableBg    walk.Color
}

var currentTheme = Theme{
	Background: walk.RGB(49, 51, 56),
	InputBg:    walk.RGB(30, 31, 34),
	InputText:  walk.RGB(219, 222, 225),
	ButtonBg:   walk.RGB(78, 80, 88),
	TableBg:    walk.RGB(60, 62, 70),
}

type tableStyler struct{}

func (s *tableStyler) StyleCell(style *walk.CellStyle) {
	style.BackgroundColor = currentTheme.TableBg
	style.TextColor = currentTheme.InputText
}

type serverTableModel struct {
	walk.TableModelBase
	rows [][3]string
}

func (m *serverTableModel) RowCount() int { return len(m.rows) }

func (m *serverTableModel) Value(row, col int) interface{} {
	if row < 0 || row >= len(m.rows) || col < 0 || col >= 3 {
		return ""
	}
	return m.rows[row][col]
}

func (m *serverTableModel) SetValue(row, col int, value interface{}) error { return nil }

func (m *serverTableModel) Reset(rows [][3]string) {
	m.rows = rows
	m.PublishRowsReset()
}

func stripBorder(hwnd win.HWND) {
	if hwnd == 0 {
		return
	}
	style := win.GetWindowLong(hwnd, win.GWL_STYLE)
	style &^= win.WS_BORDER
	win.SetWindowLong(hwnd, win.GWL_STYLE, style)

	ex := win.GetWindowLong(hwnd, win.GWL_EXSTYLE)
	ex &^= win.WS_EX_CLIENTEDGE
	win.SetWindowLong(hwnd, win.GWL_EXSTYLE, ex)

	win.SetWindowPos(hwnd, 0, 0, 0, 0, 0,
		win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_FRAMECHANGED)
}

func applyTheme(mw *walk.MainWindow,
	edits []*walk.TextEdit,
	lineEdits []*walk.LineEdit,
	buttons []*walk.PushButton,
	tables []*walk.TableView,
) {
	if mw == nil {
		return
	}
	setTitleBarDark(mw.Handle())
	allowDark(mw.Handle())

	bgBrush, _ := walk.NewSolidColorBrush(currentTheme.Background)
	mw.SetBackground(bgBrush)

	inputBrush, _ := walk.NewSolidColorBrush(currentTheme.InputBg)
	tableBrush, _ := walk.NewSolidColorBrush(currentTheme.TableBg)

	for _, e := range edits {
		if e != nil {
			hwnd := e.Handle()
			allowDark(hwnd)
			setTheme(hwnd, "DarkMode_Explorer")
			e.SetBackground(inputBrush)
			e.SetTextColor(currentTheme.InputText)
			stripBorder(hwnd)
		}
	}
	for _, le := range lineEdits {
		if le != nil {
			hwnd := le.Handle()
			allowDark(hwnd)
			setTheme(hwnd, "DarkMode_Explorer")
			le.SetBackground(inputBrush)
			le.SetTextColor(currentTheme.InputText)
			stripBorder(hwnd)
		}
	}

	// Кнопки: BS_OWNERDRAW + подклассим родителей для WM_DRAWITEM.
	buttonParents := map[win.HWND]bool{}
	for _, b := range buttons {
		if b != nil {
			hwnd := b.Handle()
			allowDark(hwnd)
			setTheme(hwnd, "")
			style := win.GetWindowLong(hwnd, win.GWL_STYLE)
			style |= bsOwnerDraw
			win.SetWindowLong(hwnd, win.GWL_STYLE, style)
			win.SetWindowPos(hwnd, 0, 0, 0, 0, 0,
				win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_FRAMECHANGED)
			win.InvalidateRect(hwnd, nil, true)
			if parent := win.GetParent(hwnd); parent != 0 {
				buttonParents[parent] = true
			}
		}
	}
	for parent := range buttonParents {
		subclass(parent, roleMain)
	}

	for _, tv := range tables {
		if tv != nil {
			hwnd := tv.Handle()
			allowDark(hwnd)
			setTheme(hwnd, "DarkMode_Explorer")
			tv.SetBackground(tableBrush)

			win.SendMessage(hwnd, lvmSetBkColor, 0, uintptr(uint32(currentTheme.TableBg)))
			win.SendMessage(hwnd, lvmSetTextBkColor, 0, uintptr(uint32(currentTheme.TableBg)))
			win.SendMessage(hwnd, lvmSetTextColor, 0, uintptr(uint32(currentTheme.InputText)))

			subclass(hwnd, roleTable)

			header := win.HWND(win.SendMessage(hwnd, lvmGetHeader, 0, 0))
			if header != 0 {
				allowDark(header)
				setTheme(header, "DarkMode_ItemsView")
				subclass(header, roleHeader)
			}
		}
	}
}

// ---------- Шрифты ----------

func applyFonts(logTextEdit *walk.TextEdit, countryTable *walk.TableView,
	lineEdits []*walk.LineEdit, buttons []*walk.PushButton) {

	var err error
	uiFont, err = walk.NewFont("Segoe UI", 9, 0)
	if err != nil {
		logLine("uiFont error: " + err.Error())
		uiFont = nil
	}
	emojiFont, err = walk.NewFont("Segoe UI Emoji", 10, 0)
	if err != nil {
		logLine("emojiFont error: " + err.Error())
		emojiFont = uiFont
	}

	if uiFont != nil {
		for _, le := range lineEdits {
			if le != nil {
				le.SetFont(uiFont)
			}
		}
		for _, b := range buttons {
			if b != nil {
				b.SetFont(uiFont)
			}
		}
	}
	if emojiFont != nil {
		if countryTable != nil {
			countryTable.SetFont(emojiFont)
		}
		if logTextEdit != nil {
			logTextEdit.SetFont(emojiFont)
		}
	}
}

// ---------- Логирование ----------

func logLine(s string) {
	ts := time.Now().Format("15:04:05")
	line := fmt.Sprintf("[%s] %s\r\n", ts, s)
	if logEdit != nil {
		logEdit.AppendText(line)
	}
}

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func logToFile(name, content string) {
	_ = os.WriteFile(filepath.Join(exeDir(), name), []byte(content), 0644)
}

func loadIconSafe(path string) (ico *walk.Icon) {
	defer func() { _ = recover() }()
	i, err := walk.NewIconFromFile(path)
	if err != nil || i == nil {
		return nil
	}
	return i
}

// ---------- Настройки ----------

type appSettings struct {
	WarpPath string `json:"warp_path"`
	SubURL   string `json:"sub_url"`
}

func settingsPath() string {
	return filepath.Join(exeDir(), "settings.json")
}

func loadSettings() appSettings {
	var s appSettings
	data, err := os.ReadFile(settingsPath())
	if err != nil {
		return s
	}
	_ = json.Unmarshal(data, &s)
	return s
}

func saveSettings(s appSettings) {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(settingsPath(), data, 0644)
}

func saveWarpPath(p string) {
	s := loadSettings()
	s.WarpPath = p
	saveSettings(s)
}

func saveSubURL(u string) {
	s := loadSettings()
	s.SubURL = u
	saveSettings(s)
}

// ---------- box.Context ----------

func newBoxContext(ctx context.Context) context.Context {
	return box.Context(ctx,
		include.InboundRegistry(),
		include.OutboundRegistry(),
		include.EndpointRegistry(),
		include.DNSTransportRegistry(),
		include.ServiceRegistry(),
		include.CertificateProviderRegistry(),
	)
}

// ---------- Парсинг WARP ----------

type WGConf struct {
	PrivateKey string
	Address    []string
	PublicKey  string
	Endpoint   string
	MTU        int

	Jc, Jmin, Jmax int
	H1, H2, H3, H4 string
	I1             string
}

func parseWG(path string) (*WGConf, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(data)
	conf := &WGConf{MTU: 1280}
	section := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = strings.ToLower(strings.Trim(line, "[]"))
			continue
		}
		if !strings.Contains(line, "=") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		key := strings.ToLower(strings.TrimSpace(parts[0]))
		val := strings.TrimSpace(parts[1])
		switch section {
		case "interface":
			switch key {
			case "privatekey":
				conf.PrivateKey = val
			case "address":
				conf.Address = splitComma(val)
			case "mtu":
				fmt.Sscanf(val, "%d", &conf.MTU)
			case "jc":
				fmt.Sscanf(val, "%d", &conf.Jc)
			case "jmin":
				fmt.Sscanf(val, "%d", &conf.Jmin)
			case "jmax":
				fmt.Sscanf(val, "%d", &conf.Jmax)
			case "h1":
				conf.H1 = val
			case "h2":
				conf.H2 = val
			case "h3":
				conf.H3 = val
			case "h4":
				conf.H4 = val
			case "i1":
				conf.I1 = val
			}
		case "peer":
			switch key {
			case "publickey":
				conf.PublicKey = val
			case "endpoint":
				conf.Endpoint = val
			}
		}
	}
	if conf.PrivateKey == "" || conf.PublicKey == "" || conf.Endpoint == "" {
		return nil, fmt.Errorf("incomplete WARP config")
	}
	return conf, nil
}

func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitHostPort(endpoint string) (string, int) {
	host, portStr, err := net.SplitHostPort(endpoint)
	if err != nil {
		parts := strings.Split(endpoint, ":")
		if len(parts) >= 2 {
			port := 2408
			fmt.Sscanf(parts[len(parts)-1], "%d", &port)
			return strings.Join(parts[:len(parts)-1], ":"), port
		}
		return endpoint, 2408
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		port = 2408
	}
	return host, port
}

func fillWarpFields(wg *WGConf, privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit *walk.LineEdit) {
	if wg == nil {
		return
	}
	privateKeyEdit.SetText(wg.PrivateKey)
	addressEdit.SetText(strings.Join(wg.Address, ", "))
	publicKeyEdit.SetText(wg.PublicKey)
	endpointEdit.SetText(wg.Endpoint)
	mtuEdit.SetText(strconv.Itoa(wg.MTU))
}

func readWarpFields(privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit *walk.LineEdit) *WGConf {
	privateKey := strings.TrimSpace(privateKeyEdit.Text())
	address := strings.TrimSpace(addressEdit.Text())
	publicKey := strings.TrimSpace(publicKeyEdit.Text())
	endpoint := strings.TrimSpace(endpointEdit.Text())
	mtuStr := strings.TrimSpace(mtuEdit.Text())

	if privateKey == "" && publicKey == "" && endpoint == "" {
		return nil
	}
	mtu := 1280
	if m, err := strconv.Atoi(mtuStr); err == nil && m > 0 {
		mtu = m
	}
	return &WGConf{
		PrivateKey: privateKey,
		Address:    splitComma(address),
		PublicKey:  publicKey,
		Endpoint:   endpoint,
		MTU:        mtu,
	}
}

// ---------- Подписка ----------

func fetchSubscription(urlStr string) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, _ := http.NewRequest("GET", urlStr, nil)
	req.Header.Set("User-Agent", "warp-nekoray-gui/2.0")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	raw := string(body)
	if decoded, ok := tryBase64(raw); ok {
		raw = decoded
	}
	return raw, nil
}

func tryBase64(s string) (string, bool) {
	clean := strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), "\r", "")
	clean = strings.TrimSpace(clean)
	if pad := len(clean) % 4; pad != 0 {
		clean += strings.Repeat("=", 4-pad)
	}
	data, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		return "", false
	}
	return string(data), true
}

func decodeBase64Flex(s string) (string, bool) {
	s = strings.TrimSpace(s)
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if data, err := enc.DecodeString(s); err == nil {
			return string(data), true
		}
	}
	return "", false
}

func parseSubscriptionOutbounds(raw string) []SubServer {
	var result []SubServer

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var obj map[string]interface{}
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
			if obs, ok := obj["outbounds"].([]interface{}); ok {
				for _, ob := range obs {
					if m, ok := ob.(map[string]interface{}); ok {
						tag, _ := m["tag"].(string)
						if tag == "" {
							tag = fmt.Sprintf("ob-%d", len(result)+1)
							m["tag"] = tag
						}
						result = append(result, SubServer{Outbound: m, Tag: tag})
					}
				}
				if len(result) > 0 {
					return result
				}
			}
		}
	}

	for _, ln := range strings.Split(raw, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		if !strings.Contains(ln, "://") {
			continue
		}
		ob, err := uriToOutbound(ln)
		if err != nil {
			logLine("URI parse error: " + err.Error())
			continue
		}
		if ob == nil {
			continue
		}
		tag, _ := ob["tag"].(string)
		if tag == "" {
			tag = fmt.Sprintf("ob-%d", len(result)+1)
			ob["tag"] = tag
		}
		result = append(result, SubServer{Outbound: ob, Tag: tag})
	}
	return result
}

func buildDisplay(srv []SubServer) [][3]string {
	result := make([][3]string, len(srv))
	for i, s := range srv {
		ip := ""
		if v, ok := s.Outbound["server"].(string); ok {
			ip = v
		}
		ping := s.Ping
		if ping == "" {
			ping = "—"
		}
		result[i] = [3]string{
			fmt.Sprintf("%d. %s", i+1, s.Tag),
			ip,
			ping,
		}
	}
	return result
}

func uriToOutbound(uri string) (map[string]interface{}, error) {
	switch {
	case strings.HasPrefix(uri, "vless://"):
		return parseVLESS(uri)
	case strings.HasPrefix(uri, "vmess://"):
		return parseVMess(uri)
	case strings.HasPrefix(uri, "trojan://"):
		return parseTrojan(uri)
	case strings.HasPrefix(uri, "ss://"):
		return parseShadowsocks(uri)
	case strings.HasPrefix(uri, "hysteria2://") || strings.HasPrefix(uri, "hy2://"):
		return parseHysteria2(uri)
	default:
		return nil, fmt.Errorf("unsupported scheme: %s", uri[:minInt(len(uri), 20)])
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func buildTLS(q url.Values) map[string]interface{} {
	security := q.Get("security")
	sni := q.Get("sni")
	if sni == "" {
		sni = q.Get("serverName")
	}
	fp := q.Get("fp")
	if security == "" || security == "none" {
		return nil
	}
	tls := map[string]interface{}{
		"enabled": true,
	}
	if sni != "" {
		tls["server_name"] = sni
	}
	if fp != "" {
		tls["utls"] = map[string]interface{}{
			"enabled":     true,
			"fingerprint": fp,
		}
	}
	if security == "reality" {
		pbk := q.Get("pbk")
		sid := q.Get("sid")
		reality := map[string]interface{}{
			"enabled": true,
		}
		if pbk != "" {
			reality["public_key"] = pbk
		}
		if sid != "" {
			reality["short_id"] = sid
		}
		tls["reality"] = reality
	}
	return tls
}

func buildTransport(q url.Values) map[string]interface{} {
	typ := q.Get("type")
	if typ == "" || typ == "tcp" {
		if q.Get("headerType") == "http" {
			return map[string]interface{}{
				"type": "http",
				"host": []string{q.Get("host")},
				"path": q.Get("path"),
			}
		}
		return nil
	}
	switch typ {
	case "ws":
		tr := map[string]interface{}{
			"type": "ws",
		}
		if p := q.Get("path"); p != "" {
			tr["path"] = p
		}
		if h := q.Get("host"); h != "" {
			tr["headers"] = map[string]interface{}{"Host": h}
		}
		return tr
	case "grpc":
		tr := map[string]interface{}{
			"type": "grpc",
		}
		if sn := q.Get("serviceName"); sn != "" {
			tr["service_name"] = sn
		}
		return tr
	case "http":
		return map[string]interface{}{
			"type": "http",
			"host": []string{q.Get("host")},
			"path": q.Get("path"),
		}
	}
	return nil
}

func parseVLESS(uri string) (map[string]interface{}, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	if u.User == nil {
		return nil, fmt.Errorf("vless: no uuid")
	}
	uuid := u.User.Username()
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	q := u.Query()
	tag := u.Fragment
	if tag == "" {
		tag = host
	}

	ob := map[string]interface{}{
		"type":        "vless",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"uuid":        uuid,
	}
	if flow := q.Get("flow"); flow != "" {
		ob["flow"] = flow
	}
	if tls := buildTLS(q); tls != nil {
		ob["tls"] = tls
	}
	if tr := buildTransport(q); tr != nil {
		ob["transport"] = tr
	}
	return ob, nil
}

func parseVMess(uri string) (map[string]interface{}, error) {
	body := strings.TrimPrefix(uri, "vmess://")
	remark := ""
	if idx := strings.Index(body, "#"); idx != -1 {
		remark, _ = url.QueryUnescape(body[idx+1:])
		body = body[:idx]
	}
	decoded, ok := decodeBase64Flex(body)
	if !ok {
		return nil, fmt.Errorf("vmess: base64 decode failed")
	}
	var v map[string]interface{}
	if err := json.Unmarshal([]byte(decoded), &v); err != nil {
		return nil, fmt.Errorf("vmess: json: %w", err)
	}

	getStr := func(k string) string {
		if val, ok := v[k].(string); ok {
			return val
		}
		return ""
	}

	tag := getStr("ps")
	if tag == "" {
		tag = remark
	}
	if tag == "" {
		tag = getStr("add")
	}

	port := 0
	switch p := v["port"].(type) {
	case float64:
		port = int(p)
	case string:
		port, _ = strconv.Atoi(p)
	}

	aid := 0
	switch a := v["aid"].(type) {
	case float64:
		aid = int(a)
	case string:
		aid, _ = strconv.Atoi(a)
	}

	ob := map[string]interface{}{
		"type":        "vmess",
		"tag":         tag,
		"server":      getStr("add"),
		"server_port": port,
		"uuid":        getStr("id"),
		"alter_id":    aid,
		"security":    getStr("scy"),
	}
	if ob["security"] == "" {
		ob["security"] = "auto"
	}

	if getStr("tls") == "tls" {
		tls := map[string]interface{}{"enabled": true}
		if sni := getStr("sni"); sni != "" {
			tls["server_name"] = sni
		}
		if fp := getStr("fp"); fp != "" {
			tls["utls"] = map[string]interface{}{"enabled": true, "fingerprint": fp}
		}
		ob["tls"] = tls
	}

	netType := getStr("net")
	switch netType {
	case "ws":
		tr := map[string]interface{}{"type": "ws"}
		if p := getStr("path"); p != "" {
			tr["path"] = p
		}
		if h := getStr("host"); h != "" {
			tr["headers"] = map[string]interface{}{"Host": h}
		}
		ob["transport"] = tr
	case "grpc":
		tr := map[string]interface{}{"type": "grpc"}
		if sn := getStr("path"); sn != "" {
			tr["service_name"] = sn
		}
		ob["transport"] = tr
	}
	return ob, nil
}

func parseTrojan(uri string) (map[string]interface{}, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	if u.User == nil {
		return nil, fmt.Errorf("trojan: no password")
	}
	password := u.User.Username()
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	q := u.Query()
	tag := u.Fragment
	if tag == "" {
		tag = host
	}

	ob := map[string]interface{}{
		"type":        "trojan",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"password":    password,
	}
	tls := map[string]interface{}{"enabled": true}
	if sni := q.Get("sni"); sni != "" {
		tls["server_name"] = sni
	}
	if fp := q.Get("fp"); fp != "" {
		tls["utls"] = map[string]interface{}{"enabled": true, "fingerprint": fp}
	}
	ob["tls"] = tls
	if tr := buildTransport(q); tr != nil {
		ob["transport"] = tr
	}
	return ob, nil
}

func parseShadowsocks(uri string) (map[string]interface{}, error) {
	body := strings.TrimPrefix(uri, "ss://")
	remark := ""
	if idx := strings.Index(body, "#"); idx != -1 {
		remark, _ = url.QueryUnescape(body[idx+1:])
		body = body[:idx]
	}

	var method, password, host string
	var port int

	if strings.Contains(body, "@") {
		parts := strings.SplitN(body, "@", 2)
		userInfo := parts[0]
		hostPort := parts[1]

		if dec, ok := decodeBase64Flex(userInfo); ok && strings.Contains(dec, ":") {
			userInfo = dec
		}
		up := strings.SplitN(userInfo, ":", 2)
		if len(up) == 2 {
			method = up[0]
			password = up[1]
		}
		h, p, err := net.SplitHostPort(hostPort)
		if err != nil {
			return nil, fmt.Errorf("ss: %w", err)
		}
		host = h
		port, _ = strconv.Atoi(p)
	} else {
		dec, ok := decodeBase64Flex(body)
		if !ok {
			return nil, fmt.Errorf("ss: base64 decode failed")
		}
		at := strings.LastIndex(dec, "@")
		if at == -1 {
			return nil, fmt.Errorf("ss: no @ in decoded")
		}
		creds := dec[:at]
		hostPort := dec[at+1:]
		up := strings.SplitN(creds, ":", 2)
		if len(up) != 2 {
			return nil, fmt.Errorf("ss: bad creds")
		}
		method = up[0]
		password = up[1]
		h, p, err := net.SplitHostPort(hostPort)
		if err != nil {
			return nil, fmt.Errorf("ss: %w", err)
		}
		host = h
		port, _ = strconv.Atoi(p)
	}

	tag := remark
	if tag == "" {
		tag = host
	}
	return map[string]interface{}{
		"type":        "shadowsocks",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"method":      method,
		"password":    password,
	}, nil
}

// ---------- Hysteria2 ----------

func parseHysteria2(uri string) (map[string]interface{}, error) {
	rest := uri
	if strings.HasPrefix(rest, "hysteria2://") {
		rest = strings.TrimPrefix(rest, "hysteria2://")
	} else if strings.HasPrefix(rest, "hy2://") {
		rest = strings.TrimPrefix(rest, "hy2://")
	}

	tag := ""
	if idx := strings.Index(rest, "#"); idx != -1 {
		tag, _ = url.QueryUnescape(rest[idx+1:])
		rest = rest[:idx]
	}

	u, err := url.Parse("hy2://" + rest)
	if err != nil {
		return nil, fmt.Errorf("hysteria2: %w", err)
	}

	password := ""
	if u.User != nil {
		if pw, ok := u.User.Password(); ok {
			password = u.User.Username() + ":" + pw
		} else {
			password = u.User.Username()
		}
	}

	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("hysteria2: empty host")
	}

	q := u.Query()

	ports := extractHysteria2Ports(u, q)
	if len(ports) == 0 {
		ports = []int{443}
	}

	ob := map[string]interface{}{
		"type":     "hysteria2",
		"tag":      tag,
		"server":   host,
		"password": password,
	}

	if len(ports) == 1 {
		ob["server_port"] = ports[0]
	} else {
		var sp []string
		for _, p := range ports {
			sp = append(sp, fmt.Sprintf("%d:%d", p, p))
		}
		ob["server_ports"] = sp
	}

	tls := map[string]interface{}{
		"enabled": true,
	}
	sni := q.Get("sni")
	if sni == "" {
		sni = q.Get("peer")
	}
	if sni != "" {
		tls["server_name"] = sni
	}
	if q.Get("insecure") == "1" || q.Get("insecure") == "true" {
		tls["insecure"] = true
	}
	if alpn := q.Get("alpn"); alpn != "" {
		tls["alpn"] = strings.Split(alpn, ",")
	}
	ob["tls"] = tls

	obfsType := q.Get("obfs")
	if obfsType != "" && obfsType != "none" {
		obfs := map[string]interface{}{
			"type": obfsType,
		}
		if pw := q.Get("obfs-password"); pw != "" {
			obfs["password"] = pw
		}
		ob["obfs"] = obfs
	}

	if up := q.Get("upmbps"); up != "" {
		if v, err := strconv.Atoi(up); err == nil {
			ob["up_mbps"] = v
		}
	}
	if down := q.Get("downmbps"); down != "" {
		if v, err := strconv.Atoi(down); err == nil {
			ob["down_mbps"] = v
		}
	}

	if tag == "" {
		ob["tag"] = host
	}
	return ob, nil
}

func extractHysteria2Ports(u *url.URL, q url.Values) []int {
	var ports []int

	if mport := q.Get("mport"); mport != "" {
		ports = parsePortSpec(mport)
		if len(ports) > 0 {
			return ports
		}
	}

	hostPort := u.Host
	if strings.Contains(hostPort, ",") || strings.Contains(hostPort, "-") {
		if idx := strings.LastIndex(hostPort, ":"); idx != -1 {
			portSpec := hostPort[idx+1:]
			ports = parsePortSpec(portSpec)
			if len(ports) > 0 {
				return ports
			}
		}
	}

	if pStr := u.Port(); pStr != "" {
		if p, err := strconv.Atoi(pStr); err == nil {
			ports = append(ports, p)
		}
	}
	return ports
}

func parsePortSpec(spec string) []int {
	var ports []int
	parts := strings.Split(spec, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "-") {
			bounds := strings.SplitN(part, "-", 2)
			if len(bounds) == 2 {
				start, err1 := strconv.Atoi(bounds[0])
				end, err2 := strconv.Atoi(bounds[1])
				if err1 == nil && err2 == nil && start <= end && start > 0 && end <= 65535 {
					count := end - start + 1
					if count > 100 {
						count = 100
					}
					for p := start; p < start+count; p++ {
						ports = append(ports, p)
					}
				}
			}
		} else {
			if p, err := strconv.Atoi(part); err == nil && p > 0 && p <= 65535 {
				ports = append(ports, p)
			}
		}
	}
	return ports
}

// ---------- URL-пинг ----------

func pingOutbound(ctx context.Context, ob map[string]interface{}, target string, timeout time.Duration) (time.Duration, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	tag, _ := ob["tag"].(string)
	cfg := map[string]interface{}{
		"log": map[string]interface{}{"level": "error"},
		"inbounds": []interface{}{
			map[string]interface{}{
				"type":        "mixed",
				"tag":         "mixed-in",
				"listen":      "127.0.0.1",
				"listen_port": port,
			},
		},
		"outbounds": []interface{}{
			ob,
			map[string]interface{}{"type": "direct", "tag": "direct"},
		},
		"route": map[string]interface{}{
			"final": tag,
		},
	}
	cfgBytes, _ := json.Marshal(cfg)

	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	boxCtx := newBoxContext(pingCtx)

	options, err := singjson.UnmarshalExtendedContext[option.Options](boxCtx, cfgBytes)
	if err != nil {
		return 0, err
	}

	instance, err := box.New(box.Options{Context: boxCtx, Options: options})
	if err != nil {
		return 0, err
	}

	if err := instance.Start(); err != nil {
		return 0, err
	}
	defer instance.Close()

	time.Sleep(200 * time.Millisecond)

	proxyURL, _ := url.Parse(fmt.Sprintf("socks5://127.0.0.1:%d", port))
	transport := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout - 300*time.Millisecond,
	}
	defer transport.CloseIdleConnections()

	start := time.Now()
	req, err := http.NewRequestWithContext(pingCtx, "GET", target, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return elapsed, nil
}

func pingAllServers(ctx context.Context, mw *walk.MainWindow, srv []SubServer, table *walk.TableView, model *serverTableModel) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)

	for i := range srv {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if ctx.Err() != nil {
				return
			}

			ping, err := pingOutbound(ctx, srv[idx].Outbound, urlTestTarget, urlTestTimeout)

			serversMu.Lock()
			if err != nil {
				srv[idx].Ping = "ERR"
			} else {
				srv[idx].Ping = fmt.Sprintf("%dms", ping.Milliseconds())
			}
			pingStr := srv[idx].Ping
			tag := srv[idx].Tag
			display = buildDisplay(servers)
			serversMu.Unlock()

			mw.Synchronize(func() {
				if pingStr == "ERR" {
					logLine(fmt.Sprintf("[Ping] %s: ERR", tag))
				} else {
					logLine(fmt.Sprintf("[Ping] %s: %s", tag, pingStr))
				}

				serversMu.Lock()
				rows := display
				serversMu.Unlock()
				model.Reset(rows)
			})
		}(i)
	}

	wg.Wait()

	mw.Synchronize(func() {
		logLine("Ping complete")
	})
}

// ---------- Сборка конфига ----------

func buildSingBoxConfig(wg *WGConf, selected map[string]interface{}) ([]byte, error) {
	tunInbound := map[string]interface{}{
		"type":           "tun",
		"tag":            "tun-in",
		"interface_name": "warp-tun",
		"address":        []string{"172.31.255.1/30"},
		"auto_route":     true,
		"strict_route":   true,
		"stack":          "system",
	}

	var outbounds []interface{}
	var endpoints []interface{}
	defaultTag := "direct"

	if selected != nil {
		outbounds = append(outbounds, selected)
		if tag, ok := selected["tag"].(string); ok && tag != "" {
			defaultTag = tag
		}
	} else if wg != nil {
		host, port := splitHostPort(wg.Endpoint)

		peer := map[string]interface{}{
			"address":     host,
			"port":        port,
			"public_key":  wg.PublicKey,
			"allowed_ips": []string{"0.0.0.0/0", "::/0"},
		}

		warpEndpoint := map[string]interface{}{
			"type":        "wireguard",
			"tag":         "warp-out",
			"system":      false,
			"mtu":         wg.MTU,
			"address":     wg.Address,
			"private_key": wg.PrivateKey,
			"peers":       []interface{}{peer},
		}

		if wg.Jc > 0 {
			warpEndpoint["jc"] = wg.Jc
		}
		if wg.Jmin > 0 {
			warpEndpoint["jmin"] = wg.Jmin
		}
		if wg.Jmax > 0 {
			warpEndpoint["jmax"] = wg.Jmax
		}
		if wg.H1 != "" {
			warpEndpoint["h1"] = wg.H1
		}
		if wg.H2 != "" {
			warpEndpoint["h2"] = wg.H2
		}
		if wg.H3 != "" {
			warpEndpoint["h3"] = wg.H3
		}
		if wg.H4 != "" {
			warpEndpoint["h4"] = wg.H4
		}
		if wg.I1 != "" {
			warpEndpoint["i1"] = wg.I1
		}

		endpoints = append(endpoints, warpEndpoint)
		defaultTag = "warp-out"
	}

	outbounds = append(outbounds, map[string]interface{}{
		"type": "direct",
		"tag":  "direct",
	})

	route := map[string]interface{}{
		"auto_detect_interface":   true,
		"final":                   defaultTag,
		"default_domain_resolver": "google",
		"rules": []interface{}{
			map[string]interface{}{
				"protocol": "dns",
				"action":   "hijack-dns",
			},
			map[string]interface{}{
				"ip_is_private": true,
				"outbound":      "direct",
			},
		},
	}

	cfg := map[string]interface{}{
		"log": map[string]interface{}{
			"level": "info",
		},
		"dns": map[string]interface{}{
			"servers": []interface{}{
				map[string]interface{}{
					"type":   "udp",
					"server": "1.1.1.1",
					"tag":    "google",
				},
			},
		},
		"inbounds":  []interface{}{tunInbound},
		"outbounds": outbounds,
		"route":     route,
	}

	if len(endpoints) > 0 {
		cfg["endpoints"] = endpoints
	}

	return json.MarshalIndent(cfg, "", "  ")
}

// ---------- Запуск / остановка ----------

func startSingBox(configBytes []byte) error {
	vpnMu.Lock()
	if vpnRunning {
		vpnMu.Unlock()
		return fmt.Errorf("VPN already running")
	}
	vpnMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	boxCtx := newBoxContext(ctx)

	options, err := singjson.UnmarshalExtendedContext[option.Options](boxCtx, configBytes)
	if err != nil {
		cancel()
		return fmt.Errorf("decode config: %w", err)
	}

	instance, err := box.New(box.Options{Context: boxCtx, Options: options})
	if err != nil {
		cancel()
		return fmt.Errorf("create sing-box: %w", err)
	}

	if err := instance.Start(); err != nil {
		cancel()
		return fmt.Errorf("start sing-box: %w", err)
	}

	vpnMu.Lock()
	vpnRunning = true
	vpnInstance = instance
	vpnCancel = cancel
	vpnMu.Unlock()
	return nil
}

func stopSingBox() {
	vpnMu.Lock()
	inst := vpnInstance
	cancel := vpnCancel
	vpnInstance = nil
	vpnCancel = nil
	vpnRunning = false
	mode := currentMode
	currentMode = ""
	vpnMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if inst != nil {
		_ = inst.Close()
	}
	time.Sleep(500 * time.Millisecond)
	_ = mode
}

func switchMode(target string) bool {
	vpnMu.Lock()
	running := vpnRunning
	mode := currentMode
	vpnMu.Unlock()

	if !running {
		return true
	}
	if mode == target {
		return false
	}

	if mode == "warp" {
		logLine("Stopping WARP before starting VPN...")
	} else if mode == "vpn" {
		logLine("Stopping VPN before starting WARP...")
	} else {
		logLine("Stopping previous session...")
	}
	stopSingBox()
	return true
}

// ---------- GUI ----------

func main() {
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprintf("PANIC: %v\n\n%s", r, debug.Stack())
			logToFile("wngui-error.log", msg)
			_ = walk.MsgBox(nil, "Fatal", fmt.Sprintf("%v", r), walk.MsgBoxIconError)
		}
	}()

	initDarkMode()

	var mw *walk.MainWindow
	var privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit *walk.LineEdit
	var subURLEdit *walk.LineEdit
	var browseBtn, loadBtn, pingBtn, startVPNBtn, startWARPBtn, stopBtn *walk.PushButton
	var countryTable *walk.TableView
	var logTextEdit *walk.TextEdit

	tableModel := &serverTableModel{}

	var warpPath string
	settings := loadSettings()
	warpPath = settings.WarpPath

	tc := currentTheme.InputText

	mwDecl := MainWindow{
		AssignTo: &mw,
		Title:    "WARP + Nekoray VPN (sing-box-lx / AmneziaWG)",
		Size:     Size{Width: 1000, Height: 820},
		Layout:   VBox{},
		Children: []Widget{
			Label{Text: "WARP (portal.wg / AmneziaWG):", TextColor: tc},
			Composite{
				Layout: HBox{},
				Children: []Widget{
					Composite{
						Layout: VBox{},
						Children: []Widget{
							Label{Text: "PrivateKey:", TextColor: tc},
							LineEdit{AssignTo: &privateKeyEdit},
							Label{Text: "Address:", TextColor: tc},
							LineEdit{AssignTo: &addressEdit},
							Label{Text: "PublicKey:", TextColor: tc},
							LineEdit{AssignTo: &publicKeyEdit},
							Label{Text: "Endpoint:", TextColor: tc},
							LineEdit{AssignTo: &endpointEdit},
							Label{Text: "MTU:", TextColor: tc},
							LineEdit{AssignTo: &mtuEdit},
						},
					},
					Composite{
						Layout: VBox{},
						Children: []Widget{
							PushButton{
								AssignTo: &browseBtn,
								Text:     "Browse WARP .conf...",
								MinSize:  Size{Width: 140},
								OnClicked: func() {
									dlg := new(walk.FileDialog)
									dlg.Filter = "WARP config (*.conf)|*.conf|All files (*.*)|*.*"
									if ok, _ := dlg.ShowOpen(mw); ok {
										wg, err := parseWG(dlg.FilePath)
										if err != nil {
											logLine("Browse error: " + err.Error())
											return
										}
										warpPath = dlg.FilePath
										fillWarpFields(wg, privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit)
										saveWarpPath(warpPath)
										logLine("Loaded WARP config: " + dlg.FilePath)
										if wg.Jc != 0 || wg.H1 != "" || wg.I1 != "" {
											logLine("AmneziaWG parameters detected (jc/jmin/jmax/h1-h4/i1).")
										}
									}
								},
							},
							PushButton{
								AssignTo: &startWARPBtn,
								Text:     "Start WARP",
								MinSize:  Size{Width: 140},
								OnClicked: func() {
									wg := readWarpFields(privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit)
									if wg == nil {
										logLine("Start WARP error: заполните WARP-поля или загрузите .conf")
										return
									}
									if !switchMode("warp") {
										logLine("WARP already running")
										return
									}
									cfgBytes, err := buildSingBoxConfig(wg, nil)
									if err != nil {
										logLine("Config error: " + err.Error())
										return
									}
									if err := startSingBox(cfgBytes); err != nil {
										logLine("Start WARP error: " + err.Error())
										return
									}
									vpnMu.Lock()
									currentMode = "warp"
									vpnMu.Unlock()
									logLine("WARP started (AmneziaWG endpoint)")
								},
							},
						},
					},
				},
			},
			Label{Text: "Subscription URL (Nekoray):", TextColor: tc},
			Composite{
				Layout: HBox{},
				Children: []Widget{
					LineEdit{AssignTo: &subURLEdit},
					PushButton{
						AssignTo: &loadBtn,
						Text:     "Load",
						MinSize:  Size{Width: 80},
						OnClicked: func() {
							if pingCancel != nil {
								pingCancel()
								pingCancel = nil
							}

							urlStr := strings.TrimSpace(subURLEdit.Text())
							if urlStr == "" {
								logLine("Load error: пустой URL")
								return
							}
							saveSubURL(urlStr)

							logLine("Loading subscription...")
							raw, err := fetchSubscription(urlStr)
							if err != nil {
								logLine("Subscription error: " + err.Error())
								return
							}
							newServers := parseSubscriptionOutbounds(raw)

							serversMu.Lock()
							servers = newServers
							display = buildDisplay(servers)
							rows := display
							serversMu.Unlock()

							tableModel.Reset(rows)
							if len(newServers) == 0 {
								logLine("Subscription loaded, но outbounds не распознаны (формат не поддержан)")
							} else {
								logLine(fmt.Sprintf("Subscription loaded: %d outbounds", len(newServers)))
							}
						},
					},
					PushButton{
						AssignTo: &pingBtn,
						Text:     "Ping All",
						MinSize:  Size{Width: 80},
						OnClicked: func() {
							serversMu.Lock()
							srv := servers
							count := len(srv)
							serversMu.Unlock()

							if count == 0 {
								logLine("Ping error: no servers loaded")
								return
							}

							if pingCancel != nil {
								pingCancel()
							}
							ctx, cancel := context.WithCancel(context.Background())
							pingCancel = cancel

							logLine(fmt.Sprintf("Ping started for %d servers...", count))

							go pingAllServers(ctx, mw, srv, countryTable, tableModel)
						},
					},
				},
			},
			Label{Text: "Countries (Server / IP / Ping):", TextColor: tc},
			TableView{
				AssignTo:  &countryTable,
				Model:     tableModel,
				Columns: []TableViewColumn{
					{Title: "Server", Width: 340},
					{Title: "IP", Width: 180},
					{Title: "Ping", Width: 100},
				},
				CellStyler: &tableStyler{},
				MinSize:    Size{Height: 220},
			},
			Composite{
				Layout: HBox{},
				Children: []Widget{
					PushButton{
						AssignTo: &startVPNBtn,
						Text:     "Start VPN (subscription)",
						MinSize:  Size{Width: 180},
						OnClicked: func() {
							if countryTable == nil {
								logLine("Start VPN error: список серверов пуст")
								return
							}
							idx := countryTable.CurrentIndex()
							if idx < 0 {
								logLine("Start VPN error: выберите сервер из подписки")
								return
							}
							serversMu.Lock()
							if idx >= len(servers) {
								serversMu.Unlock()
								logLine("Start VPN error: некорректный индекс")
								return
							}
							selected := servers[idx].Outbound
							serversMu.Unlock()

							if !switchMode("vpn") {
								logLine("VPN already running")
								return
							}

							cfgBytes, err := buildSingBoxConfig(nil, selected)
							if err != nil {
								logLine("Config error: " + err.Error())
								return
							}
							if err := startSingBox(cfgBytes); err != nil {
								logLine("Start VPN error: " + err.Error())
								return
							}
							vpnMu.Lock()
							currentMode = "vpn"
							vpnMu.Unlock()
							tag, _ := selected["tag"].(string)
							logLine("VPN started via subscription server: " + tag)
						},
					},
					PushButton{
						AssignTo: &stopBtn,
						Text:     "Stop",
						MinSize:  Size{Width: 120},
						OnClicked: func() {
							vpnMu.Lock()
							mode := currentMode
							running := vpnRunning
							vpnMu.Unlock()
							if !running {
								logLine("Nothing running")
								return
							}
							stopSingBox()
							if mode == "warp" {
								logLine("WARP stopped")
							} else if mode == "vpn" {
								logLine("VPN stopped")
							} else {
								logLine("Stopped")
							}
						},
					},
				},
			},
			Label{Text: "Log:", TextColor: tc},
			TextEdit{
				AssignTo: &logTextEdit,
				ReadOnly: true,
				VScroll:  true,
				MinSize:  Size{Height: 150},
			},
		},
	}

	if err := mwDecl.Create(); err != nil {
		logToFile("wngui-error.log", fmt.Sprintf("Create error: %v", err))
		_ = walk.MsgBox(nil, "Startup Error", err.Error(), walk.MsgBoxIconError)
		return
	}

	logEdit = logTextEdit

	if settings.SubURL != "" {
		subURLEdit.SetText(settings.SubURL)
	}
	if settings.WarpPath != "" {
		if wg, err := parseWG(settings.WarpPath); err == nil {
			fillWarpFields(wg, privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit)
		} else {
			logLine("Saved WARP config not loaded: " + err.Error())
		}
	}

	if ico := loadIconSafe(filepath.Join(exeDir(), "icon.ico")); ico != nil {
		appIcon = ico
		mw.SetIcon(ico)
	}

	applyTheme(mw,
		[]*walk.TextEdit{logTextEdit},
		[]*walk.LineEdit{subURLEdit, privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit},
		[]*walk.PushButton{browseBtn, loadBtn, pingBtn, startVPNBtn, startWARPBtn, stopBtn},
		[]*walk.TableView{countryTable},
	)

	applyFonts(logTextEdit, countryTable,
		[]*walk.LineEdit{subURLEdit, privateKeyEdit, addressEdit, publicKeyEdit, endpointEdit, mtuEdit},
		[]*walk.PushButton{browseBtn, loadBtn, pingBtn, startVPNBtn, startWARPBtn, stopBtn},
	)

	mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if pingCancel != nil {
			pingCancel()
			pingCancel = nil
		}
		vpnMu.Lock()
		running := vpnRunning
		vpnMu.Unlock()
		if running {
			logLine("Window closing, stopping VPN...")
			stopSingBox()
		}
	})

	logLine("Ready (sing-box-lx fork, with_awg)")
	if settings.WarpPath != "" {
		logLine("Restored WARP path: " + settings.WarpPath)
	}
	if settings.SubURL != "" {
		logLine("Restored subscription URL")
	}

	mw.Run()

	if pingCancel != nil {
		pingCancel()
		pingCancel = nil
	}
	vpnMu.Lock()
	running := vpnRunning
	vpnMu.Unlock()
	if running {
		stopSingBox()
	}
	if appIcon != nil {
		appIcon.Dispose()
		appIcon = nil
	}

	os.Exit(0)
}