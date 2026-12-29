//go:build linux || darwin

package feedback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The receipt database cannot distinguish a restored config from a fresh grant.
// Keep observed retirements alongside the config, scoped to its exact path.
func observeGrants(ctx context.Context, path string, snapshot os.FileInfo, registrations []hostRegistration) (map[string]bool, error) {
	base := grantStatePath(path)
	if snapshot == nil {
		if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	fd, err := unix.Open(base+".lock", unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, ErrInvalid
	}
	lock := os.NewFile(uintptr(fd), base+".lock")
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil || !privateRegular(info) {
		return nil, ErrInvalid
	}
	if err := lockGrantState(ctx, fd); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	current, err := os.Lstat(path)
	if snapshot == nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, ErrDenied
		}
	} else if err != nil || !os.SameFile(snapshot, current) || snapshot.ModTime() != current.ModTime() || snapshot.Size() != current.Size() {
		return nil, ErrDenied
	}

	state := make(map[string]bool)
	previous, err := readGrantState(base)
	if err != nil {
		return nil, err
	}
	if previous != nil && (json.Unmarshal(previous, &state) != nil || state == nil) {
		return nil, ErrInvalid
	}
	active := make(map[string]bool)
	for _, reg := range registrations {
		key := grantKey(path, reg)
		if reg.Collect {
			active[key+string(Write)] = true
		}
		if reg.Read {
			active[key+string(Read)] = true
		}
	}
	for key, granted := range state {
		if granted && !active[key] {
			state[key] = false
		}
		if !granted {
			delete(active, key)
		}
	}
	for key := range active {
		state[key] = true
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return nil, ErrInvalid
	}
	if !bytes.Equal(data, previous) {
		if err := saveGrantState(base, data); err != nil {
			return nil, ErrInvalid
		}
	}
	return active, ctx.Err()
}

func lockGrantState(ctx context.Context, fd int) error {
	wait, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()
	for {
		if err := wait.Err(); err != nil {
			return err
		}
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return wait.Err()
		case !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR):
			return ErrInvalid
		}
		select {
		case <-wait.Done():
			return wait.Err()
		case <-retry.C:
		}
	}
}

func grantStatePath(path string) string {
	return filepath.Join(filepath.Dir(path), fmt.Sprintf(".feedback-grants-%x", sha256.Sum256([]byte(path))))
}

func feedbackFileIdentity(info os.FileInfo) string {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%x:%x", stat.Dev, stat.Ino)
	}
	return ""
}

func viewGrants(ctx context.Context, path string, snapshot os.FileInfo, registrations []hostRegistration) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, nil
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(snapshot, current) || snapshot.ModTime() != current.ModTime() || snapshot.Size() != current.Size() {
		return nil, ErrDenied
	}
	previous, err := readGrantState(grantStatePath(path))
	if err != nil {
		return nil, err
	}
	state := make(map[string]bool)
	if previous != nil && (json.Unmarshal(previous, &state) != nil || state == nil) {
		return nil, ErrInvalid
	}
	active := make(map[string]bool)
	for _, reg := range registrations {
		key := grantKey(path, reg)
		for action, allowed := range map[Action]bool{Read: reg.Read, Write: reg.Collect} {
			granted, recorded := state[key+string(action)]
			if allowed && (!recorded || granted) {
				active[key+string(action)] = true
			}
		}
	}
	return active, nil
}

func privateRegular(info os.FileInfo) bool {
	return info.Mode().IsRegular() && exclusiveOwner(info) && info.Mode().Perm() == 0600
}

func readGrantState(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !privateRegular(info) {
		return nil, ErrInvalid
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrInvalid
	}
	return data, nil
}

func saveGrantState(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".feedback-grants-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func ownedByHost(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func trustedOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || ownedByHost(info))
}

func exclusiveOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && ownedByHost(info) && stat.Nlink == 1
}
