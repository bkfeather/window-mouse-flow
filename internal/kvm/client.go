//go:build windows

package kvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Client is the controlled machine: it connects to the server, injects the
// received keyboard/mouse events with SendInput and exchanges clipboard text
// and files in both directions. File contents are only pulled from the server
// when the user pastes.
type Client struct {
	cfg Config
	cb  Callbacks

	mu       sync.Mutex
	conn     *Conn
	done     chan struct{}
	sess     *clientSession
	state    string
	message  string
	peerName string
	peerAddr string
	injector InputInjector
}

// SetInputInjector overrides where received input events are injected (for
// example a proxy that forwards them to the SYSTEM permission helper). It must
// be called before Connect. A nil injector keeps the default SendInput path.
func (c *Client) SetInputInjector(inj InputInjector) {
	c.mu.Lock()
	c.injector = inj
	c.mu.Unlock()
}

func (c *Client) inputInjector() InputInjector {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.injector
}

// NewClient creates a client endpoint. Call Connect to dial the server.
func NewClient(cfg Config, cb Callbacks) *Client {
	if cfg.Name == "" {
		cfg.Name = DefaultName()
	}
	return &Client{cfg: cfg, cb: cb, state: StateStopped}
}

// Connect dials the server and completes the handshake. It returns once the
// session is established; the session keeps running in the background until
// the connection drops or Disconnect is called.
func (c *Client) Connect() error {
	addr := NormalizeAddr(c.cfg.ServerAddr)
	if addr == "" {
		return errors.New("请填写服务端地址")
	}

	c.mu.Lock()
	if c.conn != nil || c.state == StateConnecting {
		c.mu.Unlock()
		return errors.New("已连接或正在连接")
	}
	c.state = StateConnecting
	c.message = ""
	c.cfg.ServerAddr = addr
	c.mu.Unlock()
	c.publish()

	// 连接尝试与失败日志由调用方（FlowService）记录：自动重连场景下需要限流，
	// 不能每次重试都刷屏。
	fail := func(err error) error {
		c.mu.Lock()
		c.state = StateError
		c.message = err.Error()
		c.mu.Unlock()
		c.publish()
		return err
	}

	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return fail(err)
	}
	conn := newConn(nc)
	_ = nc.SetDeadline(time.Now().Add(10 * time.Second))

	w, h := LocalScreenSize()
	hello := Handshake{Version: ProtocolVersion, Name: c.cfg.Name, Role: RoleClient, ScreenW: w, ScreenH: h}
	if err := conn.WriteJSON(MsgHandshake, hello); err != nil {
		_ = nc.Close()
		return fail(err)
	}

	typ, payload, err := conn.ReadFrame()
	if err != nil {
		_ = nc.Close()
		return fail(err)
	}
	if typ != MsgHandshake {
		_ = nc.Close()
		return fail(fmt.Errorf("服务端首条消息类型错误: %d", typ))
	}
	var peer Handshake
	if err := json.Unmarshal(payload, &peer); err != nil {
		_ = nc.Close()
		return fail(fmt.Errorf("解析服务端握手失败: %w", err))
	}
	if peer.Role != RoleServer {
		_ = nc.Close()
		return fail(fmt.Errorf("对端角色为 %q，不是服务端", peer.Role))
	}
	if peer.Version != ProtocolVersion {
		_ = nc.Close()
		return fail(fmt.Errorf("协议版本不一致: 服务端=%d 本机=%d", peer.Version, ProtocolVersion))
	}
	if peer.Name == "" {
		peer.Name = "server"
	}
	_ = nc.SetDeadline(time.Time{})

	done := make(chan struct{})
	cs := &clientSession{cli: c, conn: conn, done: done}
	cs.hub = newFileHub(conn, c.cb)
	cs.recv = newFileReceiver(RecvDir(), c.cb)

	c.mu.Lock()
	if c.conn != nil || c.state != StateConnecting {
		c.mu.Unlock()
		_ = nc.Close()
		return errors.New("连接已取消")
	}
	c.conn = conn
	c.done = done
	c.sess = cs
	c.state = StateConnected
	c.peerName = peer.Name
	c.peerAddr = addr
	c.message = ""
	c.mu.Unlock()

	c.cb.log("info", "已连接到服务端 %s (%s)", peer.Name, addr)
	c.publish()

	// Clipboard sync + lazy file transfer.
	cs.clip = StartClipboardWatcher(cs.onLocalClipboard)
	cs.paste = newPasteManager(conn, c.cb, cs.clip, cs.hub, cs.recv)
	cs.clipWorker = newClipWorker(cs.runClipTask, func(fn func()) { fn() })
	// Keyboard hook that turns Ctrl+V with a pending file offer into a pull.
	if hooks, herr := startInputHooksFn(InputHandler{OnKey: cs.paste.handleClientKey}); herr != nil {
		c.cb.log("error", "安装粘贴拦截钩子失败，Ctrl+V 触发文件传输不可用: %v", herr)
	} else {
		cs.hooks = hooks
	}

	go cs.readLoop()
	return nil
}

// Done returns a channel that is closed when the current session ends
// (connection dropped or Disconnect called). It returns nil when the client is
// not connected. Used by auto-reconnect logic to detect drops.
func (c *Client) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done
}

// Disconnect closes the session and waits for it to wind down.
func (c *Client) Disconnect() {
	c.mu.Lock()
	conn := c.conn
	done := c.done
	if c.state == StateError || c.state == StateConnecting {
		c.state = StateStopped
		c.message = ""
	}
	c.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	if done != nil {
		<-done
	}
	c.publish()
}

// Status returns a snapshot of the client state.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Status{
		Role:       RoleClient,
		State:      c.state,
		PeerName:   c.peerName,
		PeerAddr:   c.peerAddr,
		ServerAddr: c.cfg.ServerAddr,
		Message:    c.message,
	}
}

func (c *Client) publish() {
	if c.cb.OnStatus != nil {
		c.cb.OnStatus(c.Status())
	}
}

// clientSession is the live state of one client connection.
type clientSession struct {
	cli        *Client
	conn       *Conn
	done       chan struct{}
	clip       *ClipboardWatcher
	clipState  clipSyncState
	clipWorker *clipWorker
	hub        *fileHub
	recv       *fileReceiver
	paste      *pasteManager
	hooks      *InputHooks
}

func (cs *clientSession) readLoop() {
	c := cs.cli
	conn := cs.conn
	var retErr error
	defer func() {
		if cs.paste != nil {
			cs.paste.Close()
		}
		if cs.hooks != nil {
			cs.hooks.Stop()
		}
		if cs.clip != nil {
			cs.clip.Stop()
		}
		_ = conn.Close()
		if cs.clipWorker != nil {
			cs.clipWorker.close()
		}

		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
			c.done = nil
			c.sess = nil
			c.peerName, c.peerAddr = "", ""
			c.state = StateStopped
			c.message = ""
		}
		c.mu.Unlock()
		close(cs.done)
		c.publish()

		if retErr != nil && !errors.Is(retErr, net.ErrClosed) {
			c.cb.log("warn", "与服务端的连接已断开: %v", retErr)
		} else {
			c.cb.log("info", "已断开与服务端的连接")
		}
	}()

	inj := c.inputInjector()
	if inj == nil {
		inj = LocalInjector()
	}
	for {
		typ, payload, err := conn.ReadFrame()
		if err != nil {
			retErr = err
			return
		}
		switch typ {
		case MsgPing:
			_ = conn.WriteFrame(MsgPong, nil)
		case MsgPong:
		case MsgMouseAbs:
			if nx, ny, derr := decodeMouseAbs(payload); derr == nil {
				inj.MouseAbs(nx, ny)
			}
		case MsgMouseButton:
			if b, down, derr := decodeMouseButton(payload); derr == nil {
				inj.MouseButton(b, down)
			}
		case MsgMouseWheel:
			if dx, dy, derr := decodeMouseWheel(payload); derr == nil {
				inj.MouseWheel(dx, dy)
			}
		case MsgKey:
			if vk, scan, ext, up, derr := decodeKey(payload); derr == nil {
				inj.Key(vk, scan, ext, up)
			}
		case MsgClipboardText:
			payloadCopy := payload
			cs.submitClipApply(func() {
				text, copiedAt := decodeClipboardText(payloadCopy)
				if copiedAt.IsZero() {
					copiedAt = time.Now()
				}
				cs.paste.ClearPending(true)
				cs.hub.ClearOffers()
				if err := cs.clip.SetText(text); err != nil {
					c.cb.log("warn", "写入剪贴板失败: %v", err)
				}
				fp := clipboardFingerprint(clipboardContent{Text: text})
				cs.clipState.setOwn(fp, copiedAt)
				cs.clipState.setPeer(fp, copiedAt)
				c.cb.clipboard(clipboardSummaryAt("recv", clipboardContent{Text: text}, copiedAt))
			})
		case MsgClipboardClear:
			cs.submitClipApply(func() {
				cs.paste.ClearPending(true)
				cs.hub.ClearOffers()
				if err := cs.clip.Clear(); err != nil {
					c.cb.log("warn", "清空剪贴板失败: %v", err)
				}
				cs.clipState.setOwn("", time.Now())
				cs.clipState.setPeer("", time.Now())
			})
		case MsgClipboardImage:
			payloadCopy := payload
			cs.submitClipApply(func() {
				img, copiedAt, derr := decodeClipboardImage(payloadCopy)
				if derr != nil {
					c.cb.log("warn", "解析剪贴板图片失败: %v", derr)
					return
				}
				if copiedAt.IsZero() {
					copiedAt = time.Now()
				}
				cs.paste.ClearPending(true)
				cs.hub.ClearOffers()
				if err := cs.clip.SetImage(img); err != nil {
					c.cb.log("warn", "写入剪贴板图片失败: %v", err)
				}
				fp := clipboardFingerprint(clipboardContent{Image: &img})
				cs.clipState.setOwn(fp, copiedAt)
				cs.clipState.setPeer(fp, copiedAt)
				c.cb.clipboard(clipboardSummaryAt("recv", clipboardContent{Image: &img}, copiedAt))
			})
		case MsgClipboardRequest:
			// The cursor is leaving the client screen: queue the clipboard
			// handoff on the serial worker (after any pending clipboard applies).
			cs.submitClip(clipTaskRespondServer)
		case MsgFilesOffer:
			var offer FilesOffer
			if err := json.Unmarshal(payload, &offer); err != nil {
				c.cb.log("warn", "解析文件清单失败: %v", err)
				continue
			}
			cs.submitClipApply(func() {
				cs.paste.OnOffer(offer)
				at := timeFromMillis(offer.CopiedAt)
				if at.IsZero() {
					at = time.Now()
				}
				cs.clipState.setOwn("", at)
				cs.clipState.setPeer(filesOfferFingerprint(offer), at)
			})
		case MsgFileStart, MsgFileData, MsgFileEnd, MsgFilesDone, MsgFilesAbort:
			cs.recv.Handle(typ, payload)
		case MsgFilePull:
			var pull FilePull
			if err := json.Unmarshal(payload, &pull); err != nil {
				c.cb.log("warn", "解析文件拉取请求失败: %v", err)
				continue
			}
			go cs.hub.Serve(pull.ID)
		default:
			c.cb.log("warn", "收到未知消息类型 %d", typ)
		}
	}
}

// onLocalClipboard runs on the clipboard watcher goroutine whenever the local
// clipboard changed by another application. Clipboard sync is switch-based, so
// a local change stays on this machine; it only invalidates a pending remote
// offer and, when the content actually changed, previously announced local
// file batches. Copying identical content again keeps the existing batch valid.
func (cs *clientSession) onLocalClipboard(c clipboardContent) {
	select {
	case <-cs.done:
		return
	default:
	}
	if cs.paste == nil || cs.hub == nil {
		return
	}
	at := time.Now()
	if cs.clip != nil {
		at = cs.clip.LastChange()
	}
	cs.paste.ClearPending(true)
	if cs.clipState.observeOwn(clipboardFingerprint(c), at) {
		cs.hub.ClearOffers()
	}
}
