//go:build windows

package main

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Config is the mount configuration shared by the GUI and the service.
// Secrets are stored DPAPI-encrypted (machine scope, so the LocalSystem
// service can decrypt what an administrator saved) and the settings folder
// is ACL-restricted to SYSTEM and Administrators.
type Config struct {
	Host        string
	Port        int
	User        string
	AuthMethod  string // "password" or "key"
	Password    string // plain text in memory only
	KeyFile     string // informational: where the key was imported from
	KeyData     string // PEM private key, plain text in memory only
	Passphrase  string // key passphrase, plain text in memory only
	RemotePath  string
	DriveLetter string // single letter, e.g. "Z"
	VolumeLabel string
	HostKey     string // pinned "SHA256:..." fingerprint

	StartWithWindows bool // service start type: automatic (mount at boot) or manual
	TrayIcon         bool // start the tray icon at logon
}

const (
	defaultHost        = ""
	defaultPort        = 22
	defaultUser        = ""
	defaultRemotePath  = "/"
	defaultDriveLetter = "Z"
	defaultHostKey     = ""

	// Only SYSTEM and Administrators can read the settings folder.
	settingsSDDL = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
)

var dpapiEntropy = []byte("Pico.PicoMountSSH/v1")

func defaultConfig() Config {
	return Config{
		Host:        defaultHost,
		Port:        defaultPort,
		User:        defaultUser,
		AuthMethod:  "password",
		RemotePath:  defaultRemotePath,
		DriveLetter: defaultDriveLetter,
		VolumeLabel: "SFTP",
		HostKey:     defaultHostKey,

		StartWithWindows: true,
		TrayIcon:         true,
	}
}

func parseBool(v string) bool {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func formatBool(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func dataDir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, appName)
}

func settingsPath() string { return filepath.Join(dataDir(), "settings.ini") }
func logPath() string      { return filepath.Join(dataDir(), "picomountssh.log") }

// ensureDataDir creates the settings folder and restricts its ACL.
func ensureDataDir() error {
	dir := dataDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return restrictACL(dir)
}

func restrictACL(path string) error {
	sd, err := windows.SecurityDescriptorFromString(settingsSDDL)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	// Owner = Administrators, so a non-admin creator keeps no WRITE_DAC.
	if admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid); err == nil {
		if windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			admins, nil, dacl, nil) == nil {
			return nil
		}
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
}

func (c *Config) Validate() error {
	switch {
	case strings.TrimSpace(c.Host) == "":
		return errors.New("Host is required.")
	case c.Port < 1 || c.Port > 65535:
		return errors.New("Port must be between 1 and 65535.")
	case strings.TrimSpace(c.User) == "":
		return errors.New("Username is required.")
	case c.AuthMethod == "password" && c.Password == "":
		return errors.New("Password is required.")
	case c.AuthMethod == "key" && c.KeyData == "":
		return errors.New("A private key file is required.")
	case !strings.HasPrefix(c.RemotePath, "/"):
		return errors.New("Remote path must be absolute (start with /).")
	case len(c.DriveLetter) != 1 || c.DriveLetter[0] < 'D' || c.DriveLetter[0] > 'Z':
		return errors.New("Drive letter must be D..Z.")
	}
	return nil
}

func (c *Config) Addr() string {
	return c.Host + ":" + strconv.Itoa(c.Port)
}

func (c *Config) MountPoint() string { return strings.ToUpper(c.DriveLetter) + ":" }

// LoadConfig reads settings.ini. A missing file returns defaults and os.ErrNotExist.
func LoadConfig() (Config, error) {
	cfg := defaultConfig()
	f, err := os.Open(settingsPath())
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch strings.ToLower(k) {
		case "host":
			cfg.Host = v
		case "port":
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Port = n
			}
		case "user":
			cfg.User = v
		case "authmethod":
			cfg.AuthMethod = strings.ToLower(v)
		case "password":
			cfg.Password, err = unprotectString(v)
		case "keyfile":
			cfg.KeyFile = v
		case "keydata":
			cfg.KeyData, err = unprotectString(v)
		case "passphrase":
			cfg.Passphrase, err = unprotectString(v)
		case "remotepath":
			cfg.RemotePath = v
		case "driveletter":
			cfg.DriveLetter = strings.ToUpper(strings.TrimSuffix(v, ":"))
		case "volumelabel":
			cfg.VolumeLabel = v
		case "hostkey":
			cfg.HostKey = v
		case "startwithwindows":
			cfg.StartWithWindows = parseBool(v)
		case "trayicon":
			cfg.TrayIcon = parseBool(v)
		}
		if err != nil {
			return cfg, fmt.Errorf("settings: cannot decrypt %s: %w", k, err)
		}
	}
	if cfg.AuthMethod != "key" {
		cfg.AuthMethod = "password"
	}
	return cfg, sc.Err()
}

// SaveConfig writes settings.ini with secrets protected by DPAPI.
func SaveConfig(cfg Config) error {
	if err := ensureDataDir(); err != nil {
		return err
	}
	var b strings.Builder
	w := func(k, v string) { b.WriteString(k + "=" + v + "\r\n") }
	b.WriteString("; " + appName + " settings. Secrets are DPAPI-encrypted (machine scope).\r\n[" + appName + "]\r\n")
	w("Host", cfg.Host)
	w("Port", strconv.Itoa(cfg.Port))
	w("User", cfg.User)
	w("AuthMethod", cfg.AuthMethod)
	for _, s := range []struct{ k, v string }{{"Password", cfg.Password}, {"KeyData", cfg.KeyData}, {"Passphrase", cfg.Passphrase}} {
		if s.v == "" {
			continue
		}
		enc, err := protectString(s.v)
		if err != nil {
			return fmt.Errorf("DPAPI encrypt %s: %w", s.k, err)
		}
		w(s.k, enc)
	}
	w("KeyFile", cfg.KeyFile)
	w("RemotePath", cfg.RemotePath)
	w("DriveLetter", cfg.DriveLetter)
	w("VolumeLabel", cfg.VolumeLabel)
	w("HostKey", cfg.HostKey)
	w("StartWithWindows", formatBool(cfg.StartWithWindows))
	w("TrayIcon", formatBool(cfg.TrayIcon))
	tmp := settingsPath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, settingsPath())
}

// --- DPAPI -----------------------------------------------------------------

const (
	cryptprotectUIForbidden  = 0x1
	cryptprotectLocalMachine = 0x4
)

func blob(b []byte) *windows.DataBlob {
	if len(b) == 0 {
		return &windows.DataBlob{}
	}
	return &windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
}

func protectString(s string) (string, error) {
	var out windows.DataBlob
	name, _ := windows.UTF16PtrFromString(appName)
	if err := windows.CryptProtectData(blob([]byte(s)), name, blob(dpapiEntropy), 0, nil,
		cryptprotectUIForbidden|cryptprotectLocalMachine, &out); err != nil {
		return "", err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	enc := unsafe.Slice(out.Data, out.Size)
	return "dpapi:" + base64.StdEncoding.EncodeToString(enc), nil
}

func unprotectString(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	raw, ok := strings.CutPrefix(s, "dpapi:")
	if !ok {
		return "", errors.New("value is not DPAPI-protected")
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", err
	}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(blob(data), nil, blob(dpapiEntropy), 0, nil,
		cryptprotectUIForbidden, &out); err != nil {
		return "", err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return string(unsafe.Slice(out.Data, out.Size)), nil
}
