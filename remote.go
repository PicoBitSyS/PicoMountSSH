//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// HostKeyError is returned when the server key is not the pinned one.
type HostKeyError struct {
	Fingerprint string
	Pinned      string
}

func (e *HostKeyError) Error() string {
	if e.Pinned == "" {
		return "host key is not pinned yet: " + e.Fingerprint
	}
	return fmt.Sprintf("HOST KEY MISMATCH: server sent %s, expected %s", e.Fingerprint, e.Pinned)
}

var errOffline = errors.New("server offline (reconnect pending)")

func sshClientConfig(cfg *Config) (*ssh.ClientConfig, error) {
	var auth []ssh.AuthMethod
	switch cfg.AuthMethod {
	case "key":
		var signer ssh.Signer
		var err error
		if cfg.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(cfg.KeyData), []byte(cfg.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(cfg.KeyData))
		}
		if err != nil {
			return nil, fmt.Errorf("private key: %w", err)
		}
		auth = append(auth, ssh.PublicKeys(signer))
	default:
		pw := cfg.Password
		auth = append(auth, ssh.Password(pw),
			ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range ans {
					ans[i] = pw
				}
				return ans, nil
			}))
	}
	pinned := cfg.HostKey
	return &ssh.ClientConfig{
		User:          cfg.User,
		Auth:          auth,
		Timeout:       15 * time.Second,
		ClientVersion: "SSH-2.0-" + appName + "_" + appVersion,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			fp := ssh.FingerprintSHA256(key)
			if pinned == "" || fp != pinned {
				return &HostKeyError{Fingerprint: fp, Pinned: pinned}
			}
			return nil
		},
	}, nil
}

// remote is one live SSH connection with its SFTP session.
type remote struct {
	ssh  *ssh.Client
	sftp *sftp.Client
	gen  uint64
	once sync.Once
	dead chan struct{} // closed when the SSH transport ends
}

// isDead reports whether the transport has ended, waiting up to d for it.
func (r *remote) isDead(d time.Duration) bool {
	select {
	case <-r.dead:
		return true
	case <-time.After(d):
		return false
	}
}

func (r *remote) close() {
	r.once.Do(func() {
		_ = r.sftp.Close()
		_ = r.ssh.Close()
	})
}

func dialRemote(cfg *Config) (*remote, error) {
	cc, err := sshClientConfig(cfg)
	if err != nil {
		return nil, err
	}
	sc, err := ssh.Dial("tcp", cfg.Addr(), cc)
	if err != nil {
		var hk *HostKeyError
		if errors.As(err, &hk) {
			return nil, hk
		}
		return nil, err
	}
	fc, err := sftp.NewClient(sc, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		_ = sc.Close()
		return nil, fmt.Errorf("sftp subsystem: %w", err)
	}
	r := &remote{ssh: sc, sftp: fc, dead: make(chan struct{})}
	go func() { _ = sc.Wait(); close(r.dead) }()
	return r, nil
}

// connMgr keeps one shared connection and reconnects lazily after failures.
type connMgr struct {
	cfg      Config
	mu       sync.Mutex
	cur      *remote
	gen      uint64
	lastFail time.Time
	lastErr  error
	closed   bool
}

func newConnMgr(cfg Config) *connMgr { return &connMgr{cfg: cfg} }

const reconnectHoldoff = 3 * time.Second

func (m *connMgr) get() (*remote, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errOffline
	}
	if m.cur != nil {
		return m.cur, nil
	}
	if time.Since(m.lastFail) < reconnectHoldoff {
		return nil, errOffline
	}
	r, err := dialRemote(&m.cfg)
	if err != nil {
		if m.lastErr == nil || m.lastErr.Error() != err.Error() {
			log.Printf("[ERR] connect %s: %v", m.cfg.Addr(), err)
		}
		m.lastFail, m.lastErr = time.Now(), err
		return nil, err
	}
	m.gen++
	r.gen = m.gen
	m.cur, m.lastErr = r, nil
	log.Printf("[OK] connected to %s as %s (session %d)", m.cfg.Addr(), m.cfg.User, r.gen)
	go m.keepalive(r)
	return r, nil
}

// drop discards r if it is still the current connection.
func (m *connMgr) drop(r *remote, why error) {
	m.mu.Lock()
	if m.cur == r {
		m.cur = nil
		log.Printf("[WARN] connection %d lost: %v", r.gen, why)
	}
	m.mu.Unlock()
	r.close()
}

func (m *connMgr) keepalive(r *remote) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-r.dead:
			m.drop(r, errors.New("ssh transport closed"))
			return
		case <-t.C:
			res := make(chan error, 1)
			go func() {
				_, _, err := r.ssh.SendRequest("keepalive@openssh.com", true, nil)
				res <- err
			}()
			select {
			case err := <-res:
				if err != nil {
					m.drop(r, fmt.Errorf("keepalive: %v", err))
					return
				}
			case <-time.After(20 * time.Second):
				m.drop(r, errors.New("keepalive timeout"))
				return
			}
		}
	}
}

func (m *connMgr) close() {
	m.mu.Lock()
	m.closed = true
	r := m.cur
	m.cur = nil
	m.mu.Unlock()
	if r != nil {
		r.close()
	}
}

// do runs fn on the current connection, reconnecting and retrying once if
// the connection itself failed (not for ordinary file errors).
func (m *connMgr) do(fn func(c *sftp.Client) error) error {
	for attempt := 0; attempt < 2; attempt++ {
		r, err := m.get()
		if err != nil {
			return err
		}
		err = fn(r.sftp)
		if !transportErr(err) {
			return err
		}
		m.drop(r, err)
	}
	return errOffline
}

// isConnErr tells transport failures apart from normal SFTP status errors.
func isConnErr(err error) bool {
	if err == nil {
		return false
	}
	// pkg/sftp wraps a lost connection as "ErrSSHFxConnectionLost: EOF", so
	// this check must come before the io.EOF one.
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrExist) {
		return false
	}
	var st *sftp.StatusError
	if errors.As(err, &st) {
		c := st.FxCode()
		return c == sftp.ErrSSHFxConnectionLost || c == sftp.ErrSSHFxNoConnection
	}
	if errors.Is(err, errOffline) {
		return false
	}
	return true
}

// transportErr is isConnErr for operations that never legitimately return
// io.EOF: pkg/sftp returns a bare io.EOF when it cannot send on a closed
// channel, which looks exactly like an end-of-file result.
func transportErr(err error) bool {
	return isConnErr(err) || errors.Is(err, io.EOF)
}

// testConnection is used by the GUI: dial, check the remote folder, close.
func testConnection(cfg Config) (string, error) {
	r, err := dialRemote(&cfg)
	if err != nil {
		return "", err
	}
	defer r.close()
	fi, err := r.sftp.Stat(cfg.RemotePath)
	if err != nil {
		return "", fmt.Errorf("remote path %s: %w", cfg.RemotePath, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("remote path %s is not a folder", cfg.RemotePath)
	}
	entries, err := r.sftp.ReadDir(cfg.RemotePath)
	if err != nil {
		return "", fmt.Errorf("list %s: %w", cfg.RemotePath, err)
	}
	return fmt.Sprintf("Connected to %s as %s. %s is a folder with %d entries.",
		cfg.Addr(), cfg.User, cfg.RemotePath, len(entries)), nil
}
