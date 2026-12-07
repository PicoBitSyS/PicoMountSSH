//go:build windows

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/pkg/sftp"
	"github.com/winfsp/cgofuse/fuse"
	"golang.org/x/crypto/ssh"
)

// testServer is a local SSH server with an in-memory SFTP subsystem.
type testServer struct {
	ln    net.Listener
	fp    string
	mu    sync.Mutex
	conns []net.Conn
}

func startTestServer(t *testing.T) *testServer {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == "tester" && string(pw) == "secret" {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	conf.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ts := &testServer{ln: ln, fp: ssh.FingerprintSHA256(signer.PublicKey())}
	handlers := diskLike(sftp.InMemHandler()) // shared across connections, like a real disk
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			ts.mu.Lock()
			ts.conns = append(ts.conns, nc)
			ts.mu.Unlock()
			go serveConn(nc, conf, handlers)
		}
	}()
	t.Cleanup(func() { ln.Close(); ts.kill() })
	return ts
}

func serveConn(nc net.Conn, conf *ssh.ServerConfig, h sftp.Handlers) {
	_, chans, reqs, err := ssh.NewServerConn(nc, conf)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "no")
			continue
		}
		ch, in, err := nch.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range in {
				ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
				_ = req.Reply(ok, nil)
				if ok {
					go func() {
						srv := sftp.NewRequestServer(ch, h)
						_ = srv.Serve()
						_ = srv.Close()
					}()
				}
			}
		}()
	}
}

// diskLike hides memFile.TransferError: the in-memory mock poisons a file
// forever after an aborted transfer, which a real disk server never does.
func diskLike(h sftp.Handlers) sftp.Handlers {
	w := &cleanFiles{get: h.FileGet, put: h.FilePut}
	h.FileGet, h.FilePut = w, w
	return h
}

type cleanFiles struct {
	get sftp.FileReader
	put sftp.FileWriter
}

type plainRW struct{ sftp.WriterAtReaderAt }

func (c *cleanFiles) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	f, err := c.get.Fileread(r)
	if err != nil {
		return nil, err
	}
	return struct{ io.ReaderAt }{f}, nil
}

func (c *cleanFiles) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	f, err := c.put.Filewrite(r)
	if err != nil {
		return nil, err
	}
	return struct{ io.WriterAt }{f}, nil
}

func (c *cleanFiles) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) {
	f, err := c.put.(sftp.OpenFileWriter).OpenFile(r)
	if err != nil {
		return nil, err
	}
	return plainRW{f}, nil
}

// kill drops every open connection (simulates a network outage).
func (ts *testServer) kill() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, c := range ts.conns {
		_ = c.Close()
	}
	ts.conns = nil
}

func (ts *testServer) config() Config {
	_, port, _ := net.SplitHostPort(ts.ln.Addr().String())
	p, _ := strconv.Atoi(port)
	c := defaultConfig()
	c.Host, c.Port, c.User, c.Password, c.HostKey = "127.0.0.1", p, "tester", "secret", ts.fp
	c.RemotePath = "/"
	return c
}

func TestHostKeyPinning(t *testing.T) {
	ts := startTestServer(t)
	c := ts.config()
	c.HostKey = "SHA256:wrong"
	_, err := dialRemote(&c)
	var hk *HostKeyError
	if !errors.As(err, &hk) || hk.Fingerprint != ts.fp {
		t.Fatalf("want HostKeyError with %s, got %v", ts.fp, err)
	}
	c.HostKey = ""
	if _, err := dialRemote(&c); !errors.As(err, &hk) {
		t.Fatalf("unpinned key must be refused, got %v", err)
	}
	c = ts.config()
	c.Password = "bad"
	if _, err := dialRemote(&c); err == nil || errors.As(err, &hk) {
		t.Fatalf("want auth failure, got %v", err)
	}
}

func TestFileSystemOps(t *testing.T) {
	ts := startTestServer(t)
	cm := newConnMgr(ts.config())
	defer cm.close()
	fsys := newSFTPFS(cm, "/")

	must := func(rc int, what string) {
		t.Helper()
		if rc != 0 {
			t.Fatalf("%s: rc=%d", what, rc)
		}
	}
	must(fsys.Mkdir("/dir", 0o777), "mkdir")
	rc, fh := fsys.Create("/dir/a.txt", fuse.O_RDWR|fuse.O_CREAT, 0o666)
	must(rc, "create")
	if n := fsys.Write("/dir/a.txt", []byte("hello world"), 0, fh); n != 11 {
		t.Fatalf("write n=%d", n)
	}
	buf := make([]byte, 32)
	if n := fsys.Read("/dir/a.txt", buf, 6, fh); n != 5 || string(buf[:n]) != "world" {
		t.Fatalf("read %d %q", n, buf[:n])
	}
	must(fsys.Truncate("/dir/a.txt", 5, fh), "ftruncate")
	must(fsys.Release("/dir/a.txt", fh), "release")

	var st fuse.Stat_t
	must(fsys.Getattr("/dir/a.txt", &st, ^uint64(0)), "getattr")
	if st.Size != 5 || st.Mode&fuse.S_IFMT != fuse.S_IFREG {
		t.Fatalf("stat size=%d mode=%o", st.Size, st.Mode)
	}
	if rc := fsys.Getattr("/dir/missing", &st, ^uint64(0)); rc != -fuse.ENOENT {
		t.Fatalf("missing: rc=%d", rc)
	}

	// rename over an existing file (Windows "save via temp file" pattern)
	rc, fh = fsys.Create("/dir/b.tmp", fuse.O_WRONLY|fuse.O_CREAT, 0o666)
	must(rc, "create b")
	fsys.Write("/dir/b.tmp", []byte("new"), 0, fh)
	must(fsys.Release("/dir/b.tmp", fh), "release b")
	must(fsys.Rename("/dir/b.tmp", "/dir/a.txt"), "rename replace")

	var names []string
	must(fsys.Readdir("/dir", func(name string, _ *fuse.Stat_t, _ int64) bool {
		names = append(names, name)
		return true
	}, 0, 0), "readdir")
	if len(names) != 3 || names[2] != "a.txt" {
		t.Fatalf("readdir: %v", names)
	}
	must(fsys.Getattr("/dir/a.txt", &st, ^uint64(0)), "getattr after rename")
	if st.Size != 3 {
		t.Fatalf("after rename size=%d", st.Size)
	}

	var sfs fuse.Statfs_t
	must(fsys.Statfs("/", &sfs), "statfs")

	must(fsys.Unlink("/dir/a.txt"), "unlink")
	must(fsys.Rmdir("/dir"), "rmdir")
	if rc := fsys.Getattr("/dir", &st, ^uint64(0)); rc != -fuse.ENOENT {
		t.Fatalf("rmdir left dir: rc=%d", rc)
	}
}

func TestReconnect(t *testing.T) {
	ts := startTestServer(t)
	cm := newConnMgr(ts.config())
	defer cm.close()
	fsys := newSFTPFS(cm, "/")

	rc, fh := fsys.Create("/r.bin", fuse.O_RDWR|fuse.O_CREAT, 0o666)
	if rc != 0 {
		t.Fatalf("create rc=%d", rc)
	}
	fsys.Write("/r.bin", []byte("0123456789"), 0, fh)

	ts.kill() // network drop: the open handle must be reopened transparently

	buf := make([]byte, 4)
	if n := fsys.Read("/r.bin", buf, 2, fh); n != 4 || string(buf) != "2345" {
		t.Fatalf("read after reconnect: n=%d %q", n, buf)
	}
	fsys.Release("/r.bin", fh)
	ts.kill()
	var st fuse.Stat_t
	fsys.invalidate("/r.bin")
	if rc := fsys.Getattr("/r.bin", &st, ^uint64(0)); rc != 0 || st.Size != 10 {
		t.Fatalf("getattr after reconnect rc=%d size=%d", rc, st.Size)
	}
}

func TestDPAPIRoundTrip(t *testing.T) {
	enc, err := protectString("p@ss wörd")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := unprotectString(enc)
	if err != nil || dec != "p@ss wörd" {
		t.Fatalf("got %q %v", dec, err)
	}
	if _, err := unprotectString("plain"); err == nil {
		t.Fatal("plain text must be rejected")
	}
}

// TestNASHostKey checks a chosen server's host key without logging in
// (the handshake is aborted before authentication). Opt-in:
// PICOMOUNT_NAS_ADDR=host:port and PICOMOUNT_NAS_HOSTKEY=SHA256:...
func TestNASHostKey(t *testing.T) {
	addr := os.Getenv("PICOMOUNT_NAS_ADDR")
	want := os.Getenv("PICOMOUNT_NAS_HOSTKEY")
	if addr == "" || want == "" {
		t.Skip("set PICOMOUNT_NAS_ADDR and PICOMOUNT_NAS_HOSTKEY to probe a server")
	}
	errStop := errors.New("stop before auth")
	var got string
	_, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User: "probe",
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
			got = ssh.FingerprintSHA256(k)
			return errStop
		},
	})
	if !errors.Is(err, errStop) && got == "" {
		t.Fatalf("dial: %v", err)
	}
	if got != want {
		t.Fatalf("host key %s, expected %s", got, want)
	}
}
