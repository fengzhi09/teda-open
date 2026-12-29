//go:build linux

package backend

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func (s *Service) openWebResource(rel string) (*os.File, error) {
	s.mu.Lock()
	root := s.scopes[s.cfg.Workspace]
	if s.closed || root == nil {
		s.mu.Unlock()
		return nil, errors.New("closed root")
	}
	dir, err := root.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY, 0)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	bound, err := dir.Stat()
	if err != nil {
		return nil, err
	}
	current, err := os.Stat(s.cfg.Workspace)
	if err != nil || !os.SameFile(bound, current) {
		return nil, errors.New("root replaced")
	}
	fd, err := unix.Openat(int(dir.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { unix.Close(fd) }()
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return nil, err
		}
		unix.Close(fd)
		fd = next
	}
	result, err := unix.Openat(fd, parts[len(parts)-1], unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(result), rel)
	var stat unix.Stat_t
	if err := unix.Fstat(result, &stat); err != nil || stat.Nlink != 1 {
		file.Close()
		return nil, errors.New("invalid file identity")
	}
	return file, nil
}

func openHostResource(ctx context.Context, target string) error {
	if !hostResourceAvailable() {
		return errors.New("desktop unavailable")
	}
	return hostResourceCommand(ctx, target).Run()
}

func hostResourceAvailable() bool {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	info, err := os.Stat("/usr/bin/gio")
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return false
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0
}

func hostResourceCommand(ctx context.Context, target string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/usr/bin/gio", "open", target)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	for _, key := range []string{"HOME", "DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "LANG"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	return cmd
}
