//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/winfsp/cgofuse/fuse"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceName        = "PicoMountSSH"
	serviceDisplayName = "Pico Mount SSH"
	serviceDescription = "Mounts a remote SFTP folder as a local drive letter at boot (WinFsp)."
)

// --- logging ---------------------------------------------------------------

func setupLogging(prefix string) {
	_ = ensureDataDir()
	p := logPath()
	if fi, err := os.Stat(p); err == nil && fi.Size() > 5<<20 {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.SetOutput(io.Discard)
		return
	}
	log.SetOutput(f)
	log.SetFlags(log.LstdFlags)
	log.SetPrefix(prefix + " ")
}

// --- WinFsp detection --------------------------------------------------------

// winfspDir returns the WinFsp install folder, or "" if WinFsp is missing.
// cgofuse panics on Mount without WinFsp, so always check first.
func winfspDir() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\WinFsp`, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return ""
	}
	defer k.Close()
	dir, _, err := k.GetStringValue("InstallDir")
	if err != nil || dir == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(dir, "bin", "winfsp-x64.dll")); err != nil {
		return ""
	}
	return dir
}

func driveInUse(letter string) bool {
	if letter == "" {
		return false
	}
	mask, _ := windows.GetLogicalDrives()
	return mask&(1<<uint(strings.ToUpper(letter)[0]-'A')) != 0
}

// --- mount runner ------------------------------------------------------------

type mounter struct {
	cfg  Config
	stop chan struct{}
	done chan struct{}

	mu   sync.Mutex
	host *fuse.FileSystemHost
	cm   *connMgr
}

func newMounter(cfg Config) *mounter {
	return &mounter{cfg: cfg, stop: make(chan struct{}), done: make(chan struct{})}
}

func (m *mounter) sleep(d time.Duration) bool {
	select {
	case <-m.stop:
		return false
	case <-time.After(d):
		return true
	}
}

// run connects (with backoff), mounts, and re-mounts if the mount ends.
func (m *mounter) run() {
	defer close(m.done)
	backoff := 5 * time.Second
	for {
		select {
		case <-m.stop:
			return
		default:
		}
		if winfspDir() == "" {
			log.Printf("[ERR] WinFsp is not installed; install it from https://winfsp.dev/rel/")
			if !m.sleep(60 * time.Second) {
				return
			}
			continue
		}
		cm := newConnMgr(m.cfg)
		if _, err := cm.get(); err != nil {
			cm.close()
			var hk *HostKeyError
			if errors.As(err, &hk) {
				log.Printf("[ERR] %v - open the app and run Test connection", err)
				backoff = 5 * time.Minute
			}
			if !m.sleep(backoff) {
				return
			}
			if backoff < time.Minute {
				backoff *= 2
			}
			continue
		}
		backoff = 5 * time.Second
		if driveInUse(m.cfg.DriveLetter) {
			log.Printf("[ERR] drive %s is already in use", m.cfg.MountPoint())
			cm.close()
			if !m.sleep(30 * time.Second) {
				return
			}
			continue
		}
		ok := m.mountOnce(cm)
		cm.close()
		log.Printf("[INFO] mount loop ended (ok=%v)", ok)
		if !m.sleep(10 * time.Second) {
			return
		}
	}
}

func (m *mounter) mountOnce(cm *connMgr) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fsys := newSFTPFS(cm, m.cfg.RemotePath)
	host := fuse.NewFileSystemHost(fsys)
	host.SetCapReaddirPlus(true)
	host.SetCapCaseInsensitive(false)
	label := m.cfg.VolumeLabel
	if label == "" {
		label = "SFTP"
	}
	opts := []string{
		"-o", "uid=-1", "-o", "gid=-1",
		"-o", "umask=000",
		"-o", "volname=" + label,
		"-o", "FileSystemName=NTFS",
	}
	m.mu.Lock()
	m.host, m.cm = host, cm
	m.mu.Unlock()
	log.Printf("[INFO] mounting %s:%s on %s", m.cfg.Addr(), m.cfg.RemotePath, m.cfg.MountPoint())
	// The \\.\X: form makes WinFsp register the volume with the Mount
	// Manager. Without it GetFinalPathNameByHandleW fails on the drive, so
	// Node/Electron apps (fs.realpath.native) reject folders on it.
	ok := host.Mount(`\\.\`+m.cfg.MountPoint(), opts)
	m.mu.Lock()
	m.host, m.cm = nil, nil
	m.mu.Unlock()
	return ok
}

func (m *mounter) shutdown() {
	close(m.stop)
	m.mu.Lock()
	host, cm := m.host, m.cm
	m.mu.Unlock()
	if host != nil {
		host.Unmount()
	}
	if cm != nil {
		cm.close()
	}
	select {
	case <-m.done:
	case <-time.After(20 * time.Second):
		log.Printf("[WARN] mount did not stop within 20s")
	}
}

// --- SCM handler -------------------------------------------------------------

type service struct{}

func (service) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	st <- svc.Status{State: svc.StartPending}
	cfg, err := LoadConfig()
	if err != nil {
		log.Printf("[ERR] load settings: %v", err)
		return true, 1
	}
	if err := cfg.Validate(); err != nil {
		log.Printf("[ERR] settings: %v", err)
		return true, 2
	}
	// The mount runs in a child process: WinFsp's FUSE loop registers itself
	// with the Service Control Manager, which fails inside a process that is
	// already a service, so the drive was unmounted right after mounting.
	sup := newSupervisor()
	go sup.run()
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	log.Printf("[OK] service started %s", appVersion)
	for c := range req {
		switch c.Cmd {
		case svc.Interrogate:
			st <- c.CurrentStatus
		case svc.Stop, svc.Shutdown:
			st <- svc.Status{State: svc.StopPending, WaitHint: 25000}
			sup.shutdown()
			log.Printf("[OK] service stopped")
			return false, 0
		}
	}
	return false, 0
}

// --- mount child process -----------------------------------------------------

const mountChildArg = "mount"

// supervisor keeps one "PicoMountSSH.exe mount" child running. Closing the
// child's stdin asks it to unmount and exit.
type supervisor struct {
	stop chan struct{}
	done chan struct{}

	mu    sync.Mutex
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

func newSupervisor() *supervisor {
	return &supervisor{stop: make(chan struct{}), done: make(chan struct{})}
}

func (s *supervisor) run() {
	defer close(s.done)
	exe, err := os.Executable()
	if err != nil {
		log.Printf("[ERR] %v", err)
		return
	}
	backoff := 5 * time.Second
	for {
		select {
		case <-s.stop:
			return
		default:
		}
		cmd := exec.Command(exe, mountChildArg)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		stdin, err := cmd.StdinPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			log.Printf("[ERR] start mount process: %v", err)
		} else {
			s.mu.Lock()
			s.cmd, s.stdin = cmd, stdin
			s.mu.Unlock()
			started := time.Now()
			err = cmd.Wait()
			s.mu.Lock()
			s.cmd, s.stdin = nil, nil
			s.mu.Unlock()
			select {
			case <-s.stop:
				return
			default:
			}
			log.Printf("[WARN] mount process exited (%v), restarting", err)
			if time.Since(started) > 2*time.Minute {
				backoff = 5 * time.Second
			}
		}
		select {
		case <-s.stop:
			return
		case <-time.After(backoff):
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}

func (s *supervisor) shutdown() {
	close(s.stop)
	s.mu.Lock()
	cmd, stdin := s.cmd, s.stdin
	s.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close() // child unmounts and exits
	}
	select {
	case <-s.done:
	case <-time.After(20 * time.Second):
		log.Printf("[WARN] mount process did not exit within 20s, killing it")
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-s.done
	}
}

// runMountChild is "PicoMountSSH.exe mount": started by the service, it
// mounts the drive and keeps it mounted until its stdin is closed.
func runMountChild() {
	setupLogging("[mnt]")
	cfg, err := LoadConfig()
	if err != nil {
		log.Printf("[ERR] load settings: %v", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		log.Printf("[ERR] settings: %v", err)
		os.Exit(2)
	}
	m := newMounter(cfg)
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin) // returns when the service closes the pipe or dies
		m.shutdown()
	}()
	m.run()
}

func runService() {
	setupLogging("[svc]")
	if err := svc.Run(serviceName, service{}); err != nil {
		log.Printf("[ERR] svc.Run: %v", err)
	}
}

// --- install / control (used by the GUI) -----------------------------------

func installedExePath() string {
	pf := os.Getenv("ProgramFiles")
	if pf == "" {
		pf = `C:\Program Files`
	}
	return filepath.Join(pf, appName, exeName)
}

type serviceState struct {
	Installed bool
	State     svc.State
	BinPath   string
}

func (s serviceState) String() string {
	if !s.Installed {
		return "not installed"
	}
	switch s.State {
	case svc.Running:
		return "running"
	case svc.Stopped:
		return "stopped"
	case svc.StartPending:
		return "starting"
	case svc.StopPending:
		return "stopping"
	}
	return fmt.Sprintf("state %d", s.State)
}

func queryService() serviceState {
	m, err := mgr.Connect()
	if err != nil {
		return serviceState{}
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return serviceState{}
	}
	defer s.Close()
	out := serviceState{Installed: true}
	if q, err := s.Query(); err == nil {
		out.State = q.State
	}
	if c, err := s.Config(); err == nil {
		out.BinPath = c.BinaryPathName
	}
	return out
}

func waitState(s *mgr.Service, want svc.State, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		q, err := s.Query()
		if err != nil {
			return err
		}
		if q.State == want {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for service state %d", want)
}

func stopService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return nil // not installed
	}
	defer s.Close()
	q, err := s.Query()
	if err != nil || q.State == svc.Stopped {
		return err
	}
	if _, err := s.Control(svc.Stop); err != nil {
		return err
	}
	return waitState(s, svc.Stopped, 30*time.Second)
}

// copySelf places the running exe at the fixed install path.
func copySelf(dst string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.EqualFold(filepath.Clean(src), filepath.Clean(dst)) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if cur, err := os.ReadFile(dst); err == nil && string(cur) == string(in) {
		_ = os.Remove(dst + ".new")
		return nil // already installed
	}
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, in, 0o755); err != nil {
		return err
	}
	// The old exe can stay locked for a few seconds after the service stops
	// (process exit, antivirus scan). Retry, then move the locked file aside:
	// Windows allows renaming an exe that is still in use.
	for i := 0; i < 20; i++ {
		if err = os.Rename(tmp, dst); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	old := dst + ".old"
	_ = os.Remove(old)
	if os.Rename(dst, old) == nil {
		if err = os.Rename(tmp, dst); err == nil {
			_ = os.Remove(old) // fails while still locked; cleaned up next time
			return nil
		}
		_ = os.Rename(old, dst)
	}
	return err
}

// installOrRestart copies the exe to Program Files, (re)registers the
// LocalSystem service (automatic or manual start) and restarts it with the
// saved settings.
func installOrRestart(atBoot bool) error {
	startType := uint32(mgr.StartManual)
	if atBoot {
		startType = mgr.StartAutomatic
	}
	if err := stopService(); err != nil {
		return fmt.Errorf("stop service: %w", err)
	}
	bin := installedExePath()
	if err := copySelf(bin); err != nil {
		return fmt.Errorf("copy exe to %s: %w", bin, err)
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		s, err = m.CreateService(serviceName, bin, mgr.Config{
			StartType:        startType,
			DisplayName:      serviceDisplayName,
			Description:      serviceDescription,
			DelayedAutoStart: false,
		}, "service")
		if err != nil {
			return fmt.Errorf("create service: %w", err)
		}
	} else {
		c, err := s.Config()
		want := `"` + bin + `" service`
		if err == nil && (!strings.EqualFold(c.BinaryPathName, want) || c.StartType != startType) {
			c.BinaryPathName = want
			c.StartType = startType
			if err := s.UpdateConfig(c); err != nil {
				s.Close()
				return fmt.Errorf("update service: %w", err)
			}
		}
	}
	defer s.Close()
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}, 86400)
	if err := s.Start(); err != nil {
		return fmt.Errorf("start service: %w", err)
	}
	return waitState(s, svc.Running, 15*time.Second)
}

func removeService() error {
	if err := stopService(); err != nil {
		return err
	}
	removeTrayTask()
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return nil
	}
	defer s.Close()
	return s.Delete()
}
