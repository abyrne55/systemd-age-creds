//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestParsePeerNameOk(t *testing.T) {
	unit, cred, err := parsePeerName("@f4b4692a71d9438e/unit/systemd-age-creds-test.service/foo")
	if err != nil {
		t.Error(err)
	}

	if unit != "systemd-age-creds-test.service" {
		t.Errorf("unit = %s; want systemd-age-creds-test.service", unit)
	}

	if cred != "foo" {
		t.Errorf("cred = %s; want foo", cred)
	}
}

func TestParsePeerNameBlank(t *testing.T) {
	_, _, err := parsePeerName("")
	if err == nil {
		t.Error("expected parse error")
	}
}

func TestActivationListener(t *testing.T) {
	socketPath := t.TempDir() + "/foo.sock"

	ln1, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Error(err)
	}
	defer func() {
		if err := ln1.Close(); err != nil {
			t.Errorf("failed to close listener: %v", err)
		}
	}()

	f1, err := ln1.(*net.UnixListener).File()
	if err != nil {
		t.Error(err)
	}

	opts, err := testOptions()
	if err != nil {
		t.Error(err)
		return
	}

	opts.Accept = false
	opts.ListenFDNames = "foo.sock"
	opts.ListenFDsStart = int(f1.Fd())

	ln2, err := activationListener(opts)
	if err != nil {
		t.Error(err)
	}

	defer func() {
		if err := ln2.Close(); err != nil {
			t.Errorf("failed to close listener: %v", err)
		}
	}()

	f2, err := ln2.File()
	if err != nil {
		t.Error(err)
	}

	if f1.Fd() != f2.Fd() {
		t.Errorf("fd = %d; want %d", f2.Fd(), f1.Fd())
	}
}

func TestStartAccept(t *testing.T) {
	sname := t.TempDir() + "/connection"
	saddr := &net.UnixAddr{Name: sname, Net: "unix"}

	ln, err := net.ListenUnix("unix", saddr)
	if err != nil {
		t.Error(err)
		return
	}
	defer func() {
		if err := ln.Close(); err != nil {
			t.Errorf("failed to close listener: %v", err)
		}
	}()

	result := make(chan error, 1)
	go func() {
		_, err := readCred("foo", sname)
		result <- err
	}()
	// Cleanup runs after the deferred closes, which give the client its EOF
	t.Cleanup(func() {
		if err := <-result; err != nil {
			t.Error(err)
		}
	})

	err = ln.SetDeadline(time.Now().Add(1 * time.Second))
	if err != nil {
		t.Error(err)
		return
	}

	conn, err := ln.AcceptUnix()
	if err != nil {
		t.Error(err)
		return
	}

	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("failed to close connection: %v", err)
		}
	}()

	f, err := conn.File()
	if err != nil {
		t.Error(err)
		return
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("failed to close file: %v", err)
		}
	}()

	opts, err := testOptions()
	if err != nil {
		t.Error(err)
		return
	}

	opts.Accept = true
	opts.ListenFDNames = "connection"
	opts.ListenFDsStart = int(f.Fd())

	err = start(t.Context(), opts)
	if err != nil {
		t.Error(err)
	}
}

func TestStartAcceptWrongIdentity(t *testing.T) {
	sname := t.TempDir() + "/connection"
	saddr := &net.UnixAddr{Name: sname, Net: "unix"}

	ln, err := net.ListenUnix("unix", saddr)
	if err != nil {
		t.Error(err)
		return
	}
	defer func() {
		if err := ln.Close(); err != nil {
			t.Errorf("failed to close listener: %v", err)
		}
	}()

	result := make(chan error, 1)
	go func() {
		_, err := readCred("foo", sname)
		result <- err
	}()
	t.Cleanup(func() {
		// Any other error means the client never reached the server
		if err := <-result; !errors.Is(err, errEmptyCred) {
			t.Errorf("readCred err = %v; want %v", err, errEmptyCred)
		}
	})

	err = ln.SetDeadline(time.Now().Add(1 * time.Second))
	if err != nil {
		t.Error(err)
		return
	}

	conn, err := ln.AcceptUnix()
	if err != nil {
		t.Error(err)
		return
	}

	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("failed to close connection: %v", err)
		}
	}()

	f, err := conn.File()
	if err != nil {
		t.Error(err)
		return
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("failed to close file: %v", err)
		}
	}()

	opts, err := testOptions()
	if err != nil {
		t.Error(err)
		return
	}

	opts.Identity = filepath.Join(opts.Dir, "test", "key2.txt")
	opts.Accept = true
	opts.ListenFDNames = "connection"
	opts.ListenFDsStart = int(f.Fd())

	err = start(t.Context(), opts)
	if err == nil {
		t.Errorf("expected server to fail to decrypt cred, but was ok")
	}
}

func TestIdleTimeoutGracefulExit(t *testing.T) {
	socketPath := t.TempDir() + "/idle.sock"
	saddr := &net.UnixAddr{Name: socketPath, Net: "unix"}

	ln, err := net.ListenUnix("unix", saddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = ln.Close()
	}()

	f, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	opts, err := testOptions()
	if err != nil {
		t.Fatal(err)
	}
	opts.Accept = false
	opts.ListenFDNames = "idle.sock"
	opts.ListenFDsStart = int(f.Fd())
	opts.IdleTimeout = 5 * time.Second

	ctx := t.Context()

	done := make(chan error, 1)
	go func() {
		done <- start(ctx, opts)
	}()

	time.Sleep(500 * time.Millisecond)

	conn, err := net.DialUnix("unix", nil, saddr)
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	_ = conn.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("server exited with error: %v", err)
		}
	case <-time.After(7 * time.Second):
		t.Error("server did not exit after idle timeout")
	}
}

func TestReadPeercred(t *testing.T) {
	l, err := net.Listen("unix", "@peercred-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := l.Close(); err != nil {
			t.Errorf("listener close error: %v", err)
		}
	}()

	ctx := t.Context()

	go func(ctx context.Context) {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		<-ctx.Done()
		if err := conn.Close(); err != nil {
			t.Errorf("conn close error: %v", err)
		}
	}(ctx)

	conn, err := net.Dial("unix", "@peercred-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("conn close error: %v", err)
		}
	}()

	cred, err := readPeercred(conn.(*net.UnixConn))
	if err != nil {
		t.Fatalf("want nil err, got %v", err)
	}

	pid, uid, gid := os.Getpid(), os.Getuid(), os.Getgid()
	if cred.Pid != int32(pid) {
		t.Errorf("pid: want %d, got %d", pid, cred.Pid)
	}
	if cred.Uid != uint32(uid) {
		t.Errorf("uid: want %d, got %d", uid, cred.Uid)
	}
	if cred.Gid != uint32(gid) {
		t.Errorf("gid: want %d, got %d", gid, cred.Gid)
	}
}

func TestParseACL(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    []uint32
		wantErr bool
	}{
		{name: "empty", data: ""},
		{name: "only comments", data: "# nobody\n\n  # indented\n"},
		{name: "uids", data: "0\n1055\n", want: []uint32{0, 1055}},
		{name: "no final newline", data: "1055", want: []uint32{1055}},
		{name: "whitespace and trailing comment", data: " \t1055  # sonarr\n1056#configarr\n", want: []uint32{1055, 1056}},
		{name: "crlf", data: "1055\r\n\r\n1056\r\n", want: []uint32{1055, 1056}},
		{name: "max", data: "4294967295", want: []uint32{4294967295}},
		{name: "negative", data: "-1", wantErr: true},
		{name: "username", data: "root", wantErr: true},
		{name: "overflow", data: "4294967296", wantErr: true},
		{name: "two per line", data: "1055 1056", wantErr: true},
		{name: "bad line after good", data: "1055\nsonarr\n", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseACL([]byte(tt.data))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v; want error %t", err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("uids = %v; want %v", got, tt.want)
			}
		})
	}
}

func TestCheckACL(t *testing.T) {
	writeACL := func(data string) func(string) error {
		return func(path string) error { return os.WriteFile(path, []byte(data), 0o600) }
	}
	dangling := func(path string) error { return os.Symlink(path+".missing", path) }
	directory := func(path string) error { return os.Mkdir(path, 0o700) }

	user := &syscall.Ucred{Uid: 1055}
	root := &syscall.Ucred{Uid: 0}

	tests := []struct {
		name    string
		setup   func(string) error
		cred    *syscall.Ucred
		require bool
		wantErr bool
	}{
		{name: "listed", setup: writeACL("1055\n"), cred: user},
		{name: "listed strict", setup: writeACL("1055\n"), cred: user, require: true},
		{name: "unlisted", setup: writeACL("1056\n"), cred: user, wantErr: true},
		{name: "root not listed", setup: writeACL("1055\n"), cred: root, wantErr: true},
		{name: "root listed", setup: writeACL("0\n"), cred: root},
		{name: "empty", setup: writeACL(""), cred: user, wantErr: true},
		{name: "malformed", setup: writeACL("1055\nbogus\n"), cred: user, wantErr: true},
		{name: "dangling symlink", setup: dangling, cred: user, wantErr: true},
		{name: "unreadable", setup: directory, cred: user, wantErr: true},
		{name: "nil peercred", setup: writeACL("0\n"), wantErr: true},
		{name: "absent", cred: user},
		{name: "absent nil peercred"},
		{name: "absent strict", cred: user, require: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "foo.age")
			if tt.setup != nil {
				if err := tt.setup(path + ".acl"); err != nil {
					t.Fatal(err)
				}
			}

			err := checkACL(path, tt.cred, tt.require)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v; want error %t", err, tt.wantErr)
			}
		})
	}
}

func TestSocketACL(t *testing.T) {
	opts, err := testOptions()
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(opts.Dir, "foo.age"))
	if err != nil {
		t.Fatal(err)
	}
	opts.Dir = t.TempDir()
	opts.CredCache = true
	if err := os.WriteFile(filepath.Join(opts.Dir, "foo.age"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	socketPath := filepath.Join(t.TempDir(), "acl.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	// request serves a single connection and returns both sides' results
	request := func() (string, error, error) {
		served := make(chan error, 1)
		go func() {
			conn, err := ln.AcceptUnix()
			if err != nil {
				served <- err
				return
			}
			served <- handleConnection(t.Context(), conn, opts)
		}()
		got, readErr := readCred("foo", socketPath)
		return got, readErr, <-served
	}

	uid := os.Getuid()
	allowed := strconv.Itoa(uid)
	denied := strconv.Itoa(uid + 1)

	// The first step populates the cache, so later denials cover cached credentials
	steps := []struct {
		acl   string
		allow bool
	}{
		{acl: allowed, allow: true},
		{acl: denied, allow: false},
		{acl: allowed, allow: true},
	}

	for _, step := range steps {
		if err := os.WriteFile(filepath.Join(opts.Dir, "foo.age.acl"), []byte(step.acl), 0o600); err != nil {
			t.Fatal(err)
		}

		got, readErr, serveErr := request()
		if step.allow && (readErr != nil || serveErr != nil || got == "") {
			t.Errorf("acl %s: got %q, read err %v, serve err %v; want credential", step.acl, got, readErr, serveErr)
		}
		if !step.allow && (serveErr == nil || got != "") {
			t.Errorf("acl %s: got %q, serve err %v; want denial", step.acl, got, serveErr)
		}
	}
}

func TestParseFlagsRequireACL(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		env     string
		want    bool
		wantErr bool
	}{
		{name: "default"},
		{name: "flag", args: []string{"-require-acl"}, want: true},
		{name: "env", env: "true", want: true},
		{name: "flag overrides env", args: []string{"-require-acl=false"}, env: "true"},
		{name: "invalid env", env: "yes", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setenv restores the original value even when the variable is then unset
			t.Setenv("AGE_REQUIRE_ACL", tt.env)
			if tt.env == "" {
				if err := os.Unsetenv("AGE_REQUIRE_ACL"); err != nil {
					t.Fatal(err)
				}
			}

			args := append([]string{"-dir", "/creds", "-identity", "/key"}, tt.args...)
			opts, err := parseFlags("test", args, io.Discard)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v; want error %t", err, tt.wantErr)
			}
			if opts.RequireACL != tt.want {
				t.Errorf("RequireACL = %t; want %t", opts.RequireACL, tt.want)
			}
		})
	}
}

func testOptions() (*options, error) {
	ageBin, err := exec.LookPath("age")
	if err != nil {
		return nil, err
	}

	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	opts := options{
		AgeBin:         ageBin,
		Identity:       filepath.Join(wd, "test", "key.txt"),
		Dir:            filepath.Join(wd, "test"),
		Accept:         false,
		ListenPID:      os.Getpid(),
		ListenFDs:      1,
		ListenFDNames:  "foo.sock",
		ListenFDsStart: 3,
		ShowVersion:    false,
	}

	return &opts, nil
}

var (
	errEmptyCred = errors.New("read zero bytes")
	clientSeq    atomic.Uint64
)

func readCred(credID string, socketPath string) (string, error) {
	// Abstract socket names are shared system-wide, so each client needs its own
	lname := fmt.Sprintf("@%d-%d/unit/test.service/%s", os.Getpid(), clientSeq.Add(1), credID)
	laddr := &net.UnixAddr{Name: lname, Net: "unix"}
	raddr := &net.UnixAddr{Name: socketPath, Net: "unix"}

	conn, err := net.DialUnix("unix", laddr, raddr)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			fmt.Printf("Warning: failed to close connection: %v\n", err)
		}
	}()

	buf, err := io.ReadAll(conn)
	if err != nil {
		return "", err
	}

	if len(buf) == 0 {
		return "", errEmptyCred
	}

	return string(buf), nil
}
