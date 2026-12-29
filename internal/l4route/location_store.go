package l4route

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"teda/internal/filelock"
	"teda/internal/privatepath"
	"teda/internal/uiprotocol"
)

const (
	locationFile       = "location.json"
	locationMarker     = ".teda-projects-root"
	locationConfigSize = 4096
)

var locationCommand = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func locationDirectory() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		var err error
		base, err = os.UserConfigDir()
		if err != nil {
			return "", errors.New("无法确定工程位置的本机配置目录")
		}
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("无法确定工程位置的本机配置目录")
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", errors.New("无法准备工程位置的本机配置目录")
	}
	teda := filepath.Join(base, "teda")
	dir := filepath.Join(teda, "web-projects")
	for _, path := range []string{base, teda, dir} {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", errors.New("无法准备工程位置的本机配置目录")
		}
		info, err := os.Lstat(path)
		check := privatepath.NoSharedWrite
		if path == dir {
			check = privatepath.Private
		}
		if err != nil || !info.IsDir() || !check(path, info) {
			return "", errors.New("工程位置的本机配置目录不安全")
		}
	}
	return dir, nil
}

func readLocation(directory string) (*locationSelection, error) {
	path := filepath.Join(directory, locationFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	unreadable := errors.New("无法核验已保存的工程位置")
	if err != nil || !info.Mode().IsRegular() || !privatepath.Private(path, info) || info.Size() > locationConfigSize {
		return nil, unreadable
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, unreadable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, unreadable
	}
	raw, err := io.ReadAll(io.LimitReader(file, locationConfigSize+1))
	var saved locationSelection
	if err != nil || len(raw) > locationConfigSize || uiprotocol.DecodeStrict(raw, &saved) != nil ||
		!validLocationName(saved.Name) || (saved.CustomName != "" && saved.CustomName != saved.Name) ||
		!validLocationHex(saved.Ref, 16) || !locationCommand.MatchString(saved.CommandID) ||
		!validLocationHex(saved.Digest, 32) || saved.Identity == "" {
		return nil, unreadable
	}
	return &saved, nil
}

// Link publishes the complete selection atomically without replacing a file
// that appeared after startup.
func writeLocation(directory string, saved locationSelection) (published bool, err error) {
	raw, err := json.Marshal(saved)
	if err != nil {
		return false, err
	}
	file, err := os.CreateTemp(directory, ".location-*.tmp")
	if err != nil {
		return false, err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return false, err
	}
	if err := os.Link(file.Name(), filepath.Join(directory, locationFile)); err != nil {
		return false, err
	}
	return true, filelock.SyncDir(directory)
}

func writeLocationMarker(root *os.Root, ref string) error {
	marker, err := root.OpenFile(locationMarker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(marker, ref)
	return errors.Join(err, marker.Sync(), marker.Close())
}

func checkLocationMarker(root *os.Root, ref string) error {
	unreadable := errors.New("工程位置的登记标记无效")
	info, err := root.Lstat(locationMarker)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(ref)) {
		return unreadable
	}
	marker, err := root.Open(locationMarker)
	if err != nil {
		return unreadable
	}
	defer marker.Close()
	opened, err := marker.Stat()
	if err != nil || !os.SameFile(info, opened) || !privatepath.PrivateFile(marker) {
		return unreadable
	}
	value, err := io.ReadAll(io.LimitReader(marker, int64(len(ref)+1)))
	if err != nil || string(value) != ref {
		return unreadable
	}
	return nil
}

func validLocationHex(value string, size int) bool {
	if len(value) != size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
