//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// constants settable at build time
var (
	AgeBin         = ""
	AgeDir         = ""
	AgeIdentity    = ""
	ListenFDsStart = 3
	Version        = "1.4.5"
)

type options struct {
	AgeBin         string
	Accept         bool
	AcceptTimeout  time.Duration
	IdleTimeout    time.Duration
	Dir            string
	Identity       string
	CredCache      bool
	ListenFDNames  string
	ListenFDs      int
	ListenFDsStart int
	ListenPID      int
	RequireACL     bool
	ShowVersion    bool
}

var credentialCache sync.Map

func parseFlags(progname string, args []string, out io.Writer) (*options, error) {
	var opts options

	defaultAgeBin := AgeBin
	if defaultAgeBin == "" {
		if path, err := exec.LookPath("age"); err == nil {
			defaultAgeBin = path
		}
	}

	flags := flag.NewFlagSet(progname, flag.ContinueOnError)
	flags.StringVar(&opts.AgeBin, "age-bin", defaultAgeBin, "path to age binary")
	flags.BoolVar(&opts.Accept, "accept", false, "assume connection already accepted")
	flags.DurationVar(&opts.AcceptTimeout, "accept-timeout", 10*time.Second, "credential load timeout")
	flags.DurationVar(&opts.IdleTimeout, "idle-timeout", 0*time.Second, "sets the time before exiting when there are no connections")
	flags.StringVar(&opts.Dir, "dir", AgeDir, "directory to store credentials in")
	flags.BoolVar(&opts.CredCache, "cred-cache", false, "enable credential caching")
	flags.StringVar(&opts.Identity, "identity", AgeIdentity, "age identity file")
	flags.StringVar(&opts.ListenFDNames, "listen-fdnames", "", "intended LISTEN_FDNAMES")
	flags.IntVar(&opts.ListenFDs, "listen-fds", 0, "intended number of LISTEN_FDS")
	flags.IntVar(&opts.ListenFDsStart, "listen-fds-start", ListenFDsStart, "intended start of LISTEN_FDS")
	flags.IntVar(&opts.ListenPID, "listen-pid", 0, "intended PID of listener")
	flags.BoolVar(&opts.RequireACL, "require-acl", false, "deny credentials that have no ACL file")
	flags.BoolVar(&opts.ShowVersion, "version", false, "print version and exit")

	envFlags := map[string]string{
		"AGE_BIN":          "age-bin",
		"AGE_DIR":          "dir",
		"AGE_IDENTITY":     "identity",
		"ACCEPT_TIMEOUT":   "accept-timeout",
		"IDLE_TIMEOUT":     "idle-timeout",
		"LISTEN_PID":       "listen-pid",
		"LISTEN_FDS_START": "listen-fds-start",
		"LISTEN_FDS":       "listen-fds",
		"LISTEN_FDNAMES":   "listen-fdnames",
		"AGE_CRED_CACHE":   "cred-cache",
		"AGE_REQUIRE_ACL":  "require-acl",
	}

	for envName, flagName := range envFlags {
		if val, ok := os.LookupEnv(envName); ok {
			if err := flags.Set(flagName, val); err != nil {
				flags.Usage()
				return &opts, fmt.Errorf("invalid value \"%s\" for flag -%s: %w", val, flagName, err)
			}

			if err := os.Unsetenv(envName); err != nil {
				return &opts, fmt.Errorf("failed to unset environment variable %s: %w", envName, err)
			}
		}
	}

	flags.SetOutput(out)

	err := flags.Parse(args)
	if err != nil {
		return &opts, err
	}

	if opts.ShowVersion {
		return &opts, nil
	}

	if opts.Dir == "" {
		flags.Usage()
		return &opts, errors.New("missing credentials directory")
	}

	if opts.Identity == "" {
		flags.Usage()
		return &opts, errors.New("missing age identity file")
	}

	if opts.ListenFDNames == "connection" {
		opts.Accept = true
	}

	return &opts, nil
}

func main() {
	opts, err := parseFlags(os.Args[0], os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	} else if err != nil {
		fmt.Printf("%v", err)
		os.Exit(2)
	}

	if opts.ShowVersion {
		fmt.Printf("systemd-age-creds %s\n", Version)
		os.Exit(0)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	fmt.Println("Starting systemd-age-creds")
	defer fmt.Println("Stopping systemd-age-creds")

	err = start(ctx, opts)
	if err != nil {
		panic(err)
	}
}

func start(ctx context.Context, opts *options) error {
	if opts.Accept {
		return startConnection(ctx, opts)
	} else {
		return startListener(ctx, opts)
	}
}

func startConnection(ctx context.Context, opts *options) error {
	conn, err := activationConnection(opts)
	if err != nil {
		return fmt.Errorf("failed to accept connection: %w", err)
	}

	return handleConnection(ctx, conn, opts)
}

func startListener(ctx context.Context, opts *options) error {
	ln, err := activationListener(opts)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var isShuttingDown atomic.Bool
	go func() {
		<-ctx.Done()
		isShuttingDown.Store(true)
		_ = ln.Close()
	}()

	var idleTimer *time.Timer
	if opts.IdleTimeout > 0 {
		idleTimer = time.AfterFunc(opts.IdleTimeout, func() {
			cancel(fmt.Errorf("idle timeout after %s", opts.IdleTimeout))
		})
	}

	fmt.Printf("Listening on %s\n", ln.Addr())

	var wg sync.WaitGroup

	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if isShuttingDown.Load() {
				fmt.Printf("Shutting down listener\n")
				break
			}
			fmt.Printf("Failed to accept connection: %v\n", err)
			return err
		}

		if idleTimer != nil {
			idleTimer.Stop()
			idleTimer.Reset(opts.IdleTimeout)
		}

		wg.Add(1)
		go func(conn *net.UnixConn, opts *options) {
			defer wg.Done()
			err := handleConnection(ctx, conn, opts)
			if err != nil {
				fmt.Printf("ERROR: %v\n", err)
			}
		}(conn, opts)
	}

	wg.Wait()
	return nil
}

func handleConnection(ctx context.Context, conn *net.UnixConn, opts *options) error {
	defer func() { _ = conn.Close() }()

	if opts.AcceptTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.AcceptTimeout)
		defer cancel()
	}

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("failed to set connection deadline: %w", err)
		}
	}

	unixAddr, ok := conn.RemoteAddr().(*net.UnixAddr)
	if !ok {
		panic("expected unix connection to return a unix addr")
	}

	unitName, credID, err := parsePeerName(unixAddr.Name)
	if err != nil {
		return err
	}

	peercred, peercredErr := readPeercred(conn)
	if peercredErr != nil {
		fmt.Printf("warn: failed to get peer credentials: %v\n", peercredErr)
	}

	if peercred != nil {
		fmt.Printf("%s (pid %d, uid %d, gid %d) requesting '%s' credential\n", unitName, peercred.Pid, peercred.Uid, peercred.Gid, credID)
	} else {
		fmt.Printf("%s requesting '%s' credential\n", unitName, credID)
	}

	filename := credID + ".age"
	path := filepath.Join(opts.Dir, filename)

	// Checked on every request, ahead of the cache, so ACL edits apply immediately
	if err := checkACL(path, peercred, opts.RequireACL); err != nil {
		uid := "unknown"
		if peercred != nil {
			uid = strconv.FormatUint(uint64(peercred.Uid), 10)
		}
		return fmt.Errorf("denied '%s' credential to %s (uid %s): %w", credID, unitName, uid, err)
	}

	var data []byte
	if opts.CredCache {
		if cached, ok := credentialCache.Load(path); ok {
			if cachedBytes, ok := cached.([]byte); ok {
				data = cachedBytes
			}
		}
	}

	if data == nil {
		var err error
		data, err = ageDecrypt(ctx, opts, path)
		if err != nil {
			return fmt.Errorf("failed to decrypt credential file %s: %w", path, err)
		}
		if opts.CredCache {
			stored := make([]byte, len(data))
			copy(stored, data)
			credentialCache.Store(path, stored)
			data = stored
		}
	}

	_, err = conn.Write(data)
	if err != nil {
		return fmt.Errorf("failed to write credential: %w", err)
	}

	return nil
}

// checkACL reports whether cred may read the credential file at path, as
// listed in path + ".acl". UID 0 gets no implicit access.
func checkACL(path string, cred *syscall.Ucred, requireACL bool) error {
	aclPath := path + ".acl"

	data, err := os.ReadFile(aclPath)
	if errors.Is(err, fs.ErrNotExist) {
		// A dangling symlink also reads as not existing, but must not allow access
		if _, lerr := os.Lstat(aclPath); errors.Is(lerr, fs.ErrNotExist) {
			if requireACL {
				return fmt.Errorf("required ACL file %s does not exist", aclPath)
			}
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("failed to read ACL: %w", err)
	}

	uids, err := parseACL(data)
	if err != nil {
		return fmt.Errorf("invalid ACL file %s: %w", aclPath, err)
	}

	if cred == nil {
		return errors.New("peer credentials unavailable")
	}

	if !slices.Contains(uids, cred.Uid) {
		return fmt.Errorf("uid not listed in %s", aclPath)
	}

	return nil
}

// parseACL reads one decimal UID per line, ignoring blank lines and # comments.
func parseACL(data []byte) ([]uint32, error) {
	var uids []uint32

	for i, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		uid, err := strconv.ParseUint(line, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid UID %q", i+1, line)
		}
		uids = append(uids, uint32(uid))
	}

	return uids, nil
}

func ageDecrypt(ctx context.Context, opts *options, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, opts.AgeBin, "--decrypt", "--identity", opts.Identity, path)

	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("age failed to decrypt '%s': %w", path, err)
	}

	return stdout.Bytes(), nil
}

func parsePeerName(s string) (string, string, error) {
	matches := regexp.MustCompile("^@.*/unit/(.*)/(.*)$").FindStringSubmatch(s)
	if matches == nil {
		return "", "", fmt.Errorf("invalid peer name: %s", s)
	}

	return matches[1], matches[2], nil
}

func readPeercred(conn *net.UnixConn) (*syscall.Ucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("unable to get raw socket connection: %w", err)
	}
	var cred *syscall.Ucred
	controlErr := raw.Control(func(fd uintptr) {
		cred, err = syscall.GetsockoptUcred(int(fd),
			syscall.SOL_SOCKET,
			syscall.SO_PEERCRED,
		)
	})
	if controlErr != nil {
		return nil, fmt.Errorf("unable to get peer credentials: %w", controlErr)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to get peer credentials: %w", err)
	}
	return cred, nil
}

func activationFile(opts *options) (*os.File, error) {
	if opts.ListenPID != os.Getpid() {
		return nil, fmt.Errorf("expected LISTEN_PID=%d, but was %d", os.Getpid(), opts.ListenPID)
	}

	fd := opts.ListenFDsStart

	if opts.ListenFDs != 1 {
		return nil, fmt.Errorf("expected LISTEN_FDS=1, but was %d", opts.ListenFDs)
	}

	names := strings.Split(opts.ListenFDNames, ":")
	if len(names) != 1 {
		return nil, fmt.Errorf("expected LISTEN_FDNAMES to set 1 name, but was '%s'", opts.ListenFDNames)
	}

	name := names[0]

	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), name)

	return f, nil
}

func activationListener(opts *options) (*net.UnixListener, error) {
	f, err := activationFile(opts)
	if err != nil {
		return nil, err
	}

	l, err := net.FileListener(f)
	if err != nil {
		return nil, err
	}

	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("failed to close file: %w", err)
	}

	unixListener, ok := l.(*net.UnixListener)
	if !ok {
		return nil, errors.New("must be a unix socket")
	}

	return unixListener, nil
}

func activationConnection(opts *options) (*net.UnixConn, error) {
	f, err := activationFile(opts)
	if err != nil {
		return nil, err
	}

	conn, err := net.FileConn(f)
	if err != nil {
		return nil, err
	}

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, errors.New("must be a unix socket")
	}

	return unixConn, nil
}
