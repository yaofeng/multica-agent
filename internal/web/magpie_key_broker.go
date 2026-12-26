package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	MagpieKeySocketEnv           = "MULTICA_MAGPIE_KEY_SOCKET"
	RuntimeMagpieKeySocketName   = "magpie-key.sock"
	DefaultCodexWrapperPath      = "/usr/local/bin/multica-codex-wrapper"
	DefaultDSHWrapperPath        = "/usr/local/bin/multica-dsh-wrapper"
	magpieKeyRequestVersion      = 1
	magpieKeySocketMaxRequest    = 4096
	magpieKeySocketMaxResponse   = 128 * 1024
	magpieKeySocketIOTimeout     = 5 * time.Second
	magpieKeySocketAcceptBackoff = 50 * time.Millisecond
)

type magpieKeyRequest struct {
	Version int    `json:"version"`
	Tool    string `json:"tool"`
}

type magpieKeyResponse struct {
	Version int    `json:"version"`
	Allowed bool   `json:"allowed"`
	APIKey  string `json:"api_key,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type magpieKeyPeer struct {
	PID int
	UID uint32
}

type magpieKeyDecision struct {
	Key     string
	BaseURL string
	Allowed bool
	Reason  string
}

type magpieKeyBroker struct {
	runtime       *RuntimeController
	path          string
	listener      net.Listener
	done          chan struct{}
	closeOnce     sync.Once
	peerIdentity  func(net.Conn) (magpieKeyPeer, bool)
	processParent func(int) (int, bool)
	daemonPID     func() (int, bool)
}

func magpieKeySocketPath(cfg Config) string {
	if strings.TrimSpace(cfg.MagpieKeySocketPath) != "" {
		return cfg.MagpieKeySocketPath
	}
	return filepath.Join(RuntimeContractForHome(cfg.Home).Dir, RuntimeMagpieKeySocketName)
}

func codexWrapperPath(cfg Config) string {
	if strings.TrimSpace(cfg.CodexWrapperPath) != "" {
		return cfg.CodexWrapperPath
	}
	return DefaultCodexWrapperPath
}

func dshWrapperPath(cfg Config) string {
	if strings.TrimSpace(cfg.DSHWrapperPath) != "" {
		return cfg.DSHWrapperPath
	}
	return DefaultDSHWrapperPath
}

func newMagpieKeyBroker(runtime *RuntimeController, path string) *magpieKeyBroker {
	broker := &magpieKeyBroker{
		runtime:       runtime,
		path:          path,
		peerIdentity:  magpieKeyPeerIdentityFromConn,
		processParent: processParentPID,
	}
	if runtime != nil {
		if runtime.magpieKeyPeerIdentity != nil {
			broker.peerIdentity = runtime.magpieKeyPeerIdentity
		}
		if runtime.magpieKeyProcessParent != nil {
			broker.processParent = runtime.magpieKeyProcessParent
		}
		if runtime.magpieKeyDaemonPID != nil {
			broker.daemonPID = runtime.magpieKeyDaemonPID
		} else if runtime.daemon != nil {
			// Resolve the PID lazily: ensureMagpieKeyBroker runs from
			// DaemonRunner.beforeStart while the runner lock is held, so
			// calling PID() here would deadlock.
			daemon := runtime.daemon
			broker.daemonPID = func() (int, bool) { return daemon.PID() }
		}
	}
	return broker
}

func prepareMagpieKeySocket(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("key socket path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("key socket directory is unsafe")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
			return errors.New("key socket path is unsafe")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (b *magpieKeyBroker) start() error {
	if b == nil {
		return errors.New("key broker is nil")
	}
	if err := prepareMagpieKeySocket(b.path); err != nil {
		return err
	}
	listener, err := net.Listen("unix", b.path)
	if err != nil {
		return err
	}
	if err := os.Chmod(b.path, 0o600); err != nil {
		_ = listener.Close()
		return err
	}
	b.listener = listener
	b.done = make(chan struct{})
	go b.serve()
	return nil
}

func (b *magpieKeyBroker) serve() {
	defer close(b.done)
	for {
		conn, err := b.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(magpieKeySocketAcceptBackoff)
			continue
		}
		go b.handle(conn)
	}
}

func (b *magpieKeyBroker) handle(conn net.Conn) {
	defer conn.Close()
	if unixConn, ok := conn.(*net.UnixConn); ok {
		_ = unixConn.SetDeadline(time.Now().Add(magpieKeySocketIOTimeout))
	}
	if b.peerIdentity == nil {
		return
	}
	peer, ok := b.peerIdentity(conn)
	if !ok || peer.PID <= 0 || peer.UID != uint32(os.Getuid()) {
		return
	}
	decoder := json.NewDecoder(io.LimitReader(conn, magpieKeySocketMaxRequest))
	var req magpieKeyRequest
	if err := decoder.Decode(&req); err != nil {
		return
	}
	if req.Version != magpieKeyRequestVersion || !isTaskTool(req.Tool) {
		return
	}
	if b.daemonPID == nil {
		return
	}
	daemonPID, ok := b.daemonPID()
	if !ok || daemonPID <= 0 {
		return
	}
	if !isProcessDescendant(peer.PID, daemonPID, b.processParent) {
		return
	}
	decision := b.runtime.authorizeTaskKeyRequest(req.Tool)
	response := magpieKeyResponse{Version: magpieKeyRequestVersion, Allowed: decision.Allowed}
	if decision.Allowed {
		response.APIKey = decision.Key
		response.BaseURL = decision.BaseURL
	} else {
		response.Reason = decision.Reason
	}
	_ = json.NewEncoder(conn).Encode(response)
}

func (b *magpieKeyBroker) close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		if b.listener != nil {
			_ = b.listener.Close()
		}
		if b.done != nil {
			select {
			case <-b.done:
			case <-time.After(200 * time.Millisecond):
			}
		}
		_ = os.Remove(b.path)
	})
}

func (c *RuntimeController) ensureMagpieKeyBroker() {
	c.keyBrokerMu.Lock()
	defer c.keyBrokerMu.Unlock()
	if c.keyBroker != nil {
		return
	}
	if c.lockErr != nil {
		return
	}
	broker := newMagpieKeyBroker(c, magpieKeySocketPath(c.cfg))
	if err := broker.start(); err != nil {
		fmt.Fprintf(c.cfg.Stderr, "[web] magpie key broker unavailable: %v\n", err)
		return
	}
	c.keyBroker = broker
}

func (c *RuntimeController) stopMagpieKeyBroker() {
	c.keyBrokerMu.Lock()
	broker := c.keyBroker
	c.keyBroker = nil
	c.keyBrokerMu.Unlock()
	broker.close()
}

func (c *RuntimeController) authorizeTaskKeyRequest(tool string) magpieKeyDecision {
	c.magpieRenderMu.Lock()
	defer c.magpieRenderMu.Unlock()
	key, baseURL, allowed, reason := c.authorizeToolKey(tool, true)
	return magpieKeyDecision{Key: key, BaseURL: baseURL, Allowed: allowed, Reason: reason}
}

func isProcessDescendant(pid, ancestor int, parentOf func(int) (int, bool)) bool {
	if pid <= 0 || ancestor <= 0 || parentOf == nil || pid == ancestor {
		return false
	}
	current := pid
	for depth := 0; depth < 128; depth++ {
		parent, ok := parentOf(current)
		if !ok || parent <= 0 || parent == current {
			return false
		}
		if parent == ancestor {
			return true
		}
		current = parent
	}
	return false
}

func processParentPID(pid int) (int, bool) {
	if pid <= 1 {
		return 0, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err == nil {
		text := string(raw)
		closeParen := strings.LastIndex(text, ")")
		if closeParen >= 0 && closeParen+2 < len(text) {
			fields := strings.Fields(text[closeParen+2:])
			if len(fields) >= 2 {
				parent, err := strconv.Atoi(fields[1])
				if err == nil && parent > 0 {
					return parent, true
				}
			}
		}
	}
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, false
	}
	parent, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || parent <= 0 {
		return 0, false
	}
	return parent, true
}
