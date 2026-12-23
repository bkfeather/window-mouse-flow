//go:build windows

package kvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Server is the main machine: it owns the physical keyboard/mouse, listens for
// one client connection over TCP and forwards input when the cursor crosses the
// configured screen edge. It also exchanges clipboard text and files.
type Server struct {
	cfg Config
	cb  Callbacks

	mu           sync.Mutex
	ln           net.Listener
	sess         *serverSession
	closed       bool
	state        string
	message      string
	peerName     string
	peerAddr     string
	remoteActive bool
}

// NewServer creates a server endpoint. Call Start to begin listening.
func NewServer(cfg Config, cb Callbacks) *Server {
	if cfg.Name == "" {
		cfg.Name = DefaultName()
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = fmt.Sprintf(":%d", DefaultPort)
	}
	if cfg.Side != SideLeft {
		cfg.Side = SideRight
	}
	return &Server{cfg: cfg, cb: cb, state: StateStopped}
}

// Start begins listening for the client.
func (s *Server) Start() error {
	s.mu.Lock()
	if s.ln != nil {
		s.mu.Unlock()
		return errors.New("服务端已在运行")
	}
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		s.state = StateError
		s.message = err.Error()
		s.closed = false
		s.mu.Unlock()
		// 监听失败日志由调用方记录（自动重试场景需要限流）。
		s.publish()
		return err
	}
	s.ln = ln
	s.closed = false
	s.state = StateListening
	s.message = ""
	s.mu.Unlock()

	s.cb.log("info", "服务端已启动，监听 %s，等待被控端连接", ln.Addr().String())
	s.publish()
	go s.acceptLoop(ln)
	return nil
}

// Stop closes the listener and the active session, if any.
func (s *Server) Stop() {
	s.mu.Lock()
	s.closed = true
	ln := s.ln
	s.ln = nil
	sess := s.sess
	s.state = StateStopped
	s.message = ""
	s.peerName, s.peerAddr, s.remoteActive = "", "", false
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	if sess != nil {
		sess.close(nil)
	}
	s.publish()
}

// Status returns a snapshot of the server state.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *Server) statusLocked() Status {
	st := Status{
		Role:         RoleServer,
		State:        s.state,
		PeerName:     s.peerName,
		PeerAddr:     s.peerAddr,
		ListenAddr:   s.cfg.ListenAddr,
		Side:         s.cfg.Side,
		RemoteActive: s.remoteActive,
		Message:      s.message,
	}
	if s.ln != nil {
		st.LocalAddr = s.ln.Addr().String()
	}
	return st
}

func (s *Server) publish() {
	if s.cb.OnStatus != nil {
		s.cb.OnStatus(s.Status())
	}
}

func (s *Server) acceptLoop(ln net.Listener) {
	for {
		nc, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			stopped := s.closed || s.ln != ln
			s.mu.Unlock()
			if !stopped {
				s.cb.log("error", "接受连接失败: %v", err)
			}
			return
		}
		s.mu.Lock()
		if s.sess != nil {
			s.mu.Unlock()
			s.cb.log("warn", "已有被控端连接，拒绝来自 %s 的新连接", nc.RemoteAddr())
			_ = nc.Close()
			continue
		}
		if s.closed || s.ln != ln {
			s.mu.Unlock()
			_ = nc.Close()
			return
		}
		sess := newServerSession(s, newConn(nc))
		s.sess = sess
		s.mu.Unlock()
		go sess.run()
	}
}

func (s *Server) setConnected(sess *serverSession, peer Handshake, addr string) {
	s.mu.Lock()
	if s.sess != sess {
		s.mu.Unlock()
		return
	}
	s.state = StateConnected
	s.peerName = peer.Name
	s.peerAddr = addr
	s.remoteActive = false
	s.message = ""
	s.mu.Unlock()
	s.publish()
}

func (s *Server) setRemote(sess *serverSession, active bool) {
	s.mu.Lock()
	if s.sess != sess {
		s.mu.Unlock()
		return
	}
	s.remoteActive = active
	s.mu.Unlock()
	s.publish()
}

func (s *Server) sessionEnded(sess *serverSession) {
	s.mu.Lock()
	if s.sess != sess {
		s.mu.Unlock()
		return
	}
	s.sess = nil
	s.peerName, s.peerAddr, s.remoteActive = "", "", false
	if !s.closed {
		s.state = StateListening
		s.message = ""
	}
	s.mu.Unlock()
	s.publish()
}

type outEvent struct {
	typ     MsgType
	payload []byte
}

type serverSession struct {
	srv        *Server
	conn       *Conn
	peer       Handshake
	outCh      chan outEvent
	clip       *ClipboardWatcher
	clipState  clipSyncState
	clipWorker *clipWorker
	hub        *fileHub
	recv       *fileReceiver
	paste      *pasteManager
	hooks      *InputHooks
	remote     atomic.Bool

	done       chan struct{}
	closeOnce  sync.Once
	disconnect error
}

func newServerSession(srv *Server, conn *Conn) *serverSession {
	return &serverSession{
		srv:   srv,
		conn:  conn,
		outCh: make(chan outEvent, 8192),
		done:  make(chan struct{}),
	}
}

func (s *serverSession) run() {
	addr := s.conn.nc.RemoteAddr().String()

	// --- handshake ---
	_ = s.conn.nc.SetDeadline(time.Now().Add(10 * time.Second))
	peer, err := s.handshake()
	if err != nil {
		s.cb().log("warn", "来自 %s 的连接握手失败: %v", addr, err)
		_ = s.conn.Close()
		s.srv.sessionEnded(s)
		return
	}
	_ = s.conn.nc.SetDeadline(time.Time{})
	s.peer = peer
	s.cb().log("info", "被控端已连接: %s (%s)，屏幕 %dx%d", peer.Name, addr, peer.ScreenW, peer.ScreenH)
	s.srv.setConnected(s, peer, addr)

	// --- clipboard + file transfer (lazy: metadata first, contents on paste) ---
	s.hub = newFileHub(s.conn, s.cb())
	s.recv = newFileReceiver(RecvDir(), s.cb())
	s.clip = StartClipboardWatcher(s.onLocalClipboard)
	s.paste = newPasteManager(s.conn, s.cb(), s.clip, s.hub, s.recv)
	s.clipWorker = newClipWorker(s.runClipTask, func(fn func()) { fn() })

	// --- low-level input hooks ---
	st := newInputState(s)
	if hooks, herr := startInputHooksFn(InputHandler{OnMouse: st.onMouse, OnKey: st.onKey}); herr != nil {
		s.cb().log("error", "安装键鼠钩子失败，跨屏键鼠不可用（剪贴板/文件互传仍可用）: %v", herr)
	} else {
		s.hooks = hooks
	}

	go s.forwardLoop()
	err = s.readLoop()
	s.close(err)
}

func (s *serverSession) cb() Callbacks { return s.srv.cb }

func (s *serverSession) handshake() (Handshake, error) {
	var peer Handshake
	typ, payload, err := s.conn.ReadFrame()
	if err != nil {
		return peer, err
	}
	if typ != MsgHandshake {
		return peer, fmt.Errorf("首条消息类型错误: %d", typ)
	}
	if err := json.Unmarshal(payload, &peer); err != nil {
		return peer, fmt.Errorf("解析握手消息失败: %w", err)
	}
	if peer.Role != RoleClient {
		return peer, fmt.Errorf("对端角色为 %q，不是被控端", peer.Role)
	}
	if peer.Version != ProtocolVersion {
		return peer, fmt.Errorf("协议版本不一致: 对端=%d 本机=%d", peer.Version, ProtocolVersion)
	}
	if peer.ScreenW <= 0 || peer.ScreenH <= 0 {
		return peer, fmt.Errorf("对端屏幕尺寸无效: %dx%d", peer.ScreenW, peer.ScreenH)
	}
	if peer.Name == "" {
		peer.Name = "client"
	}
	w, h := LocalScreenSize()
	hello := Handshake{Version: ProtocolVersion, Name: s.srv.cfg.Name, Role: RoleServer, ScreenW: w, ScreenH: h}
	if err := s.conn.WriteJSON(MsgHandshake, hello); err != nil {
		return peer, err
	}
	return peer, nil
}

func (s *serverSession) close(err error) {
	s.closeOnce.Do(func() {
		s.disconnect = err
		s.remote.Store(false)
		close(s.done)
		_ = s.conn.Close()
		if s.clipWorker != nil {
			s.clipWorker.close()
		}
		if s.paste != nil {
			s.paste.Close()
		}
		if s.hooks != nil {
			s.hooks.Stop()
		}
		if s.clip != nil {
			s.clip.Stop()
		}
		s.srv.sessionEnded(s)
		if err != nil && !errors.Is(err, net.ErrClosed) {
			s.cb().log("warn", "与被控端 %s 的连接已断开: %v", s.peer.Name, err)
		} else if err == nil {
			s.cb().log("info", "与被控端 %s 的连接已断开", s.peer.Name)
		}
	})
}

func (s *serverSession) forwardLoop() {
	for {
		select {
		case <-s.done:
			return
		case ev := <-s.outCh:
			if err := s.conn.WriteFrame(ev.typ, ev.payload); err != nil {
				s.close(err)
				return
			}
		}
	}
}

func (s *serverSession) readLoop() error {
	for {
		typ, payload, err := s.conn.ReadFrame()
		if err != nil {
			return err
		}
		switch typ {
		case MsgPing:
			_ = s.conn.WriteFrame(MsgPong, nil)
		case MsgPong:
		case MsgClipboardText:
			// 剪贴板帧交给串行 worker 应用，避免 readLoop 被剪贴板操作阻塞。
			payloadCopy := payload
			s.submitClipApply(func() {
				text, copiedAt := decodeClipboardText(payloadCopy)
				if copiedAt.IsZero() {
					copiedAt = time.Now()
				}
				s.paste.ClearPending(true)
				s.hub.ClearOffers()
				if err := s.clip.SetText(text); err != nil {
					s.cb().log("warn", "写入剪贴板失败: %v", err)
				}
				fp := clipboardFingerprint(clipboardContent{Text: text})
				s.clipState.setOwn(fp, copiedAt)
				s.clipState.setPeer(fp, copiedAt)
				s.cb().clipboard(clipboardSummaryAt("recv", clipboardContent{Text: text}, copiedAt))
			})
		case MsgClipboardClear:
			s.submitClipApply(func() {
				s.paste.ClearPending(true)
				s.hub.ClearOffers()
				if err := s.clip.Clear(); err != nil {
					s.cb().log("warn", "清空剪贴板失败: %v", err)
				}
				s.clipState.setOwn("", time.Now())
				s.clipState.setPeer("", time.Now())
			})
		case MsgClipboardImage:
			payloadCopy := payload
			s.submitClipApply(func() {
				img, copiedAt, derr := decodeClipboardImage(payloadCopy)
				if derr != nil {
					s.cb().log("warn", "解析剪贴板图片失败: %v", derr)
					return
				}
				if copiedAt.IsZero() {
					copiedAt = time.Now()
				}
				s.paste.ClearPending(true)
				s.hub.ClearOffers()
				if err := s.clip.SetImage(img); err != nil {
					s.cb().log("warn", "写入剪贴板图片失败: %v", err)
				}
				fp := clipboardFingerprint(clipboardContent{Image: &img})
				s.clipState.setOwn(fp, copiedAt)
				s.clipState.setPeer(fp, copiedAt)
				s.cb().clipboard(clipboardSummaryAt("recv", clipboardContent{Image: &img}, copiedAt))
			})
		case MsgFilesOffer:
			var offer FilesOffer
			if err := json.Unmarshal(payload, &offer); err != nil {
				s.cb().log("warn", "解析文件清单失败: %v", err)
				continue
			}
			s.submitClipApply(func() {
				s.paste.OnOffer(offer)
				at := timeFromMillis(offer.CopiedAt)
				if at.IsZero() {
					at = time.Now()
				}
				s.clipState.setOwn("", at)
				s.clipState.setPeer(filesOfferFingerprint(offer), at)
			})
		case MsgFileStart, MsgFileData, MsgFileEnd, MsgFilesDone, MsgFilesAbort:
			s.recv.Handle(typ, payload)
		case MsgFilePull:
			var pull FilePull
			if err := json.Unmarshal(payload, &pull); err != nil {
				s.cb().log("warn", "解析文件拉取请求失败: %v", err)
				continue
			}
			go s.hub.Serve(pull.ID)
		default:
			s.cb().log("warn", "收到未知消息类型 %d", typ)
		}
	}
}

// onLocalClipboard runs on the clipboard watcher goroutine whenever the local
// clipboard changed by another application. Clipboard sync is switch-based, so
// a local change stays on this machine; it only invalidates a pending remote
// offer and, when the content actually changed, previously announced local
// file batches. Copying identical content again keeps the existing batch valid.
func (s *serverSession) onLocalClipboard(c clipboardContent) {
	select {
	case <-s.done:
		return
	default:
	}
	if s.paste == nil || s.hub == nil {
		return
	}
	at := time.Now()
	if s.clip != nil {
		at = s.clip.LastChange()
	}
	s.paste.ClearPending(true)
	if s.clipState.observeOwn(clipboardFingerprint(c), at) {
		s.hub.ClearOffers()
	}
}

// ---- input handling (runs on the low-level hook thread) ----

const (
	vkControl  = 0x11
	vkMenu     = 0x12
	vkF12      = 0x7B
	vkLControl = 0xA2
	vkRControl = 0xA3
	vkLMenu    = 0xA4
	vkRMenu    = 0xA5
)

// switchEdgeMargin 是切屏后光标落点距离共享屏幕边缘的像素边距：
// 进入远端时虚拟光标落在远端屏幕内侧 2px（不再正好停在退出边界），返回
// 本机后光标也落在本机边缘内侧 2px。只保留 2px 的滞回量，避免切换后光标
// 突然弹离边缘太远，同时避免停在边界上因微小抖动立即可反向切屏。
const switchEdgeMargin = 2

type inputState struct {
	sess   *serverSession
	screen screenRect
	side   string
	peerW  int
	peerH  int

	anchorX, anchorY int32 // warp anchor (center of primary monitor)
	lastX, lastY     int32 // last raw cursor position from the hook (remote delta base)
	prevX, prevY     int32 // last position processed in local mode (edge detection)

	ctrl, alt bool
	downKeys  map[uint32]KeyEvent

	vx, vy float64 // virtual cursor on the client screen, in client pixels
}

func newInputState(s *serverSession) *inputState {
	ax, ay := primaryCenter()
	x, y := getCursorPosFn()
	return &inputState{
		sess:    s,
		screen:  virtualScreen(),
		side:    s.srv.cfg.Side,
		peerW:   s.peer.ScreenW,
		peerH:   s.peer.ScreenH,
		anchorX: ax, anchorY: ay,
		lastX: x, lastY: y,
		prevX: x, prevY: y,
		downKeys: map[uint32]KeyEvent{},
	}
}

func keyID(vk, scan uint16) uint32 {
	return uint32(vk) | uint32(scan)<<16
}

func (st *inputState) enqueue(t MsgType, payload []byte) {
	select {
	case st.sess.outCh <- outEvent{typ: t, payload: payload}:
	default: // drop when the outbound queue is full
	}
}

func (st *inputState) onMouse(ev MouseEvent) bool {
	s := st.sess
	if ev.Kind == MouseMove {
		if !s.remote.Load() {
			dx := ev.X - st.prevX
			st.prevX, st.prevY = ev.X, ev.Y
			st.lastX, st.lastY = ev.X, ev.Y
			// 到达边缘时允许 dx == 0（沿边缘上下滑动）：光标贴在屏幕边缘后
			// 系统会把 x 坐标钳制在边界，继续向外推鼠标不会产生 dx<0/>0 的
			// 坐标变化；若只认严格向外 dx，光标会永远卡在边缘无法触发切屏。
			if st.side == SideRight {
				if ev.X >= st.screen.right-1 && dx >= 0 {
					st.enterRemote(ev.Y)
					return true
				}
			} else if ev.X <= st.screen.left && dx <= 0 {
				st.enterRemote(ev.Y)
				return true
			}
			return false
		}

		// Remote mode: compute the movement delta, then pin the local cursor
		// back to the anchor so deltas never saturate at a screen edge.
		dx := ev.X - st.lastX
		dy := ev.Y - st.lastY
		if dx == 0 && dy == 0 {
			return true
		}
		// Update the base position before warping: if SetCursorPos delivers a
		// hook callback synchronously, that event has zero delta and is ignored.
		st.lastX, st.lastY = st.anchorX, st.anchorY
		setCursorPosFn(st.anchorX, st.anchorY)
		st.moveRemote(float64(dx), float64(dy))
		return true
	}

	if !s.remote.Load() {
		st.prevX, st.prevY = ev.X, ev.Y
		st.lastX, st.lastY = ev.X, ev.Y
		return false
	}

	switch ev.Kind {
	case MouseDown:
		st.enqueue(MsgMouseButton, encodeMouseButton(ev.Button, true))
	case MouseUp:
		st.enqueue(MsgMouseButton, encodeMouseButton(ev.Button, false))
	case MouseWheel:
		var wx, wy int32
		if ev.Horizontal {
			wx = ev.Delta
		} else {
			wy = ev.Delta
		}
		st.enqueue(MsgMouseWheel, encodeMouseWheel(wx, wy))
	}
	return true
}

func (st *inputState) onKey(ev KeyEvent) bool {
	if ev.Injected {
		return false
	}
	s := st.sess
	switch ev.VK {
	case vkControl, vkLControl, vkRControl:
		st.ctrl = !ev.Up
	case vkMenu, vkLMenu, vkRMenu:
		st.alt = !ev.Up
	}
	if !s.remote.Load() {
		// Local mode: Ctrl+V with a pending remote file offer triggers the
		// lazy pull/download instead of a normal paste.
		if s.paste != nil && s.paste.handleKey(ev) {
			return true
		}
		return false
	}
	if s.paste != nil {
		s.paste.trackModifiers(ev)
	}
	// Emergency hotkey: Ctrl+Alt+F12 brings the cursor back locally.
	if !ev.Up && ev.VK == vkF12 && st.ctrl && st.alt {
		st.leaveRemote()
		return true
	}
	if ev.Up {
		delete(st.downKeys, keyID(ev.VK, ev.Scan))
	} else {
		st.downKeys[keyID(ev.VK, ev.Scan)] = ev
	}
	st.enqueue(MsgKey, encodeKey(ev.VK, ev.Scan, ev.Ext, ev.Up))
	return true
}

func (st *inputState) enterRemote(fromY int32) {
	s := st.sess
	select {
	case <-s.done:
		return
	default:
	}
	if s.remote.Swap(true) {
		return
	}
	margin := switchEdgeMargin
	if maxMargin := max(0, st.peerW-1); margin > maxMargin {
		margin = maxMargin
	}
	if st.side == SideRight {
		st.vx = float64(margin)
	} else {
		st.vx = float64(max(0, st.peerW-1-margin))
	}
	fy := clamp01(float64(fromY-st.screen.top) / float64(max(1, st.screen.height-1)))
	st.vy = fy * float64(max(1, st.peerH-1))

	st.lastX, st.lastY = st.anchorX, st.anchorY
	setCursorPosFn(st.anchorX, st.anchorY)
	st.ctrl, st.alt = false, false
	if s.paste != nil {
		s.paste.resetModifiers()
	}
	st.sendAbs()

	// Hand the clipboard of the screen being left (server) to the screen being
	// entered (client). The serial clipboard worker waits for any in-flight
	// clipboard operation and coalesces rapid switches to the latest direction.
	s.submitClip(clipTaskPushToClient)
	go s.srv.cb.logf("info", fmt.Sprintf("鼠标已切换到被控端，按 %s 可立即切回本机", HotkeyLabel))
	go s.srv.setRemote(s, true)
}

func (st *inputState) moveRemote(dx, dy float64) {
	st.vx += dx
	st.vy += dy

	// Leaving the remote screen across the shared edge returns control locally.
	if st.side == SideRight {
		if st.vx < 0 {
			st.leaveRemote()
			return
		}
	} else if st.vx > float64(st.peerW-1) {
		st.leaveRemote()
		return
	}

	if st.vx < 0 {
		st.vx = 0
	}
	if st.vx > float64(st.peerW-1) {
		st.vx = float64(st.peerW - 1)
	}
	if st.vy < 0 {
		st.vy = 0
	}
	if st.vy > float64(st.peerH-1) {
		st.vy = float64(st.peerH - 1)
	}
	st.sendAbs()
}

func (st *inputState) sendAbs() {
	nx := uint16(math.Round(st.vx * 65535 / float64(max(1, st.peerW-1))))
	ny := uint16(math.Round(st.vy * 65535 / float64(max(1, st.peerH-1))))
	st.enqueue(MsgMouseAbs, encodeMouseAbs(nx, ny))
}

func (st *inputState) leaveRemote() {
	s := st.sess
	if !s.remote.Swap(false) {
		return
	}
	// Release keys that are still held down on the remote side.
	for _, k := range st.downKeys {
		st.enqueue(MsgKey, encodeKey(k.VK, k.Scan, k.Ext, true))
	}
	st.downKeys = make(map[uint32]KeyEvent)
	st.ctrl, st.alt = false, false
	if s.paste != nil {
		s.paste.resetModifiers()
	}

	// Put the local cursor a margin inside the shared edge where the remote
	// cursor left the remote screen, so jitter at the boundary does not
	// immediately re-enter the remote screen.
	var lx int32
	if st.side == SideRight {
		lx = st.screen.right - 1 - switchEdgeMargin
	} else {
		lx = st.screen.left + switchEdgeMargin
	}
	if lx < st.screen.left {
		lx = st.screen.left
	}
	if lx > st.screen.right-1 {
		lx = st.screen.right - 1
	}
	fy := clamp01(st.vy / float64(max(1, st.peerH-1)))
	ly := st.screen.top + int32(math.Round(fy*float64(max(1, st.screen.height-1))))
	if ly > st.screen.bottom-1 {
		ly = st.screen.bottom - 1
	}
	st.prevX, st.prevY = lx, ly
	st.lastX, st.lastY = lx, ly
	setCursorPosFn(lx, ly)

	// Hand the clipboard of the screen being left (client) back to the server.
	// Queued on the same serial clipboard worker.
	s.submitClip(clipTaskRequestClient)
	go s.srv.cb.logf("info", "鼠标已切回本机")
	go s.srv.setRemote(s, false)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
