//go:build windows

package main

import (
	"os"
	"strconv"
	"testing"
	"time"
)

// TestMountStaysMounted mounts a real SFTP server outside a service process
// and checks the drive stays up and is writable. Manual: needs WinFsp and
//
//	PICOMOUNT_TEST_ADDR=127.0.0.1:3392 PICOMOUNT_TEST_USER=ion PICOMOUNT_TEST_PASS=...
//	PICOMOUNT_TEST_HOSTKEY=SHA256:... PICOMOUNT_TEST_PATH=/ PICOMOUNT_TEST_DRIVE=R
func TestMountStaysMounted(t *testing.T) {
	addr := os.Getenv("PICOMOUNT_TEST_ADDR")
	if addr == "" || winfspDir() == "" {
		t.Skip("set PICOMOUNT_TEST_* and install WinFsp to run")
	}
	host, portS, _ := cutLast(addr, ":")
	port, _ := strconv.Atoi(portS)
	cfg := Config{
		Host: host, Port: port, User: os.Getenv("PICOMOUNT_TEST_USER"),
		AuthMethod: "password", Password: os.Getenv("PICOMOUNT_TEST_PASS"),
		RemotePath: os.Getenv("PICOMOUNT_TEST_PATH"), DriveLetter: os.Getenv("PICOMOUNT_TEST_DRIVE"),
		VolumeLabel: "TEST", HostKey: os.Getenv("PICOMOUNT_TEST_HOSTKEY"),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := newMounter(cfg)
	go m.run()
	defer m.shutdown()

	root := cfg.MountPoint() + `\`
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(root); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not appear", root)
		}
		time.Sleep(300 * time.Millisecond)
	}
	time.Sleep(3 * time.Second) // the old bug unmounted immediately
	p := root + "picomount_test.txt"
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write on mounted drive: %v", err)
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != "hello" {
		t.Fatalf("read back %q %v", b, err)
	}
	_ = os.Remove(p)
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("drive went away: %v", err)
	}
}

func cutLast(s, sep string) (string, string, bool) {
	for i := len(s) - len(sep); i >= 0; i-- {
		if s[i:i+len(sep)] == sep {
			return s[:i], s[i+len(sep):], true
		}
	}
	return s, "", false
}
