package control

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

var ErrDaemonRunning = errors.New("ssh-proxy daemon is already running")

// DefaultPath is shared by the user service, CLI and dashboard.
func DefaultPath() (string, error) {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(runtimeDir) {
		return "", errors.New("XDG_RUNTIME_DIR must name an absolute user runtime directory")
	}
	return filepath.Join(runtimeDir, "ssh-proxy", "control.sock"), nil
}

type Socket struct {
	listener *net.UnixListener
	lock     *os.File
}

// Acquire obtains the user-private daemon lock before any state is loaded.
// Keep the lock held until all owned tunnels have been reaped.
func Acquire(path string) (*Socket, error) {
	if !filepath.IsAbs(path) || len(path) > 107 {
		return nil, errors.New("control socket path must be absolute and fit in a Unix socket address")
	}
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create control directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("inspect control directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || !owned(info) {
		return nil, errors.New("control directory must be owned by the user with mode 0700")
	}

	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	socket := &Socket{lock: lock}
	if err := socket.listen(path); err != nil {
		socket.Close()
		return nil, err
	}
	return socket, nil
}

func (s *Socket) listen(path string) error {
	info, err := s.lock.Stat()
	if err != nil {
		return fmt.Errorf("inspect daemon lock: %w", err)
	}
	if info.Mode() != 0600 || !owned(info) {
		return errors.New("daemon lock must be a regular file owned by the user with mode 0600")
	}
	if err := syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrDaemonRunning
		}
		return fmt.Errorf("lock daemon: %w", err)
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 || !owned(info) {
			return errors.New("control socket path is occupied by an unrelated file")
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove stale control socket: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect control socket: %w", err)
	}

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listen on control socket: %w", err)
	}
	s.listener = listener
	if err := os.Chmod(path, 0600); err != nil {
		return fmt.Errorf("restrict control socket permissions: %w", err)
	}
	return nil
}

func (s *Socket) Close() {
	if s.listener != nil {
		_ = s.listener.Close()
	}
	_ = s.lock.Close()
}

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func checkPeer(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var credentials *syscall.Ucred
	var socketErr error
	if err := raw.Control(func(fd uintptr) {
		credentials, socketErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if socketErr != nil {
		return socketErr
	}
	if credentials.Uid != uint32(os.Geteuid()) {
		return errors.New("control socket peer belongs to another user")
	}
	return nil
}
