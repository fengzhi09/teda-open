package l4route

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"teda/internal/filelock"
	"teda/internal/uiprotocol"
)

var (
	ErrLocationRequired = errors.New("project location confirmation is required")
	ErrLocationName     = errors.New("invalid project location name")
	ErrLocationConflict = errors.New("project location changed or is already in use")
)

const defaultName = "TEDA-Projects"

// Location owns the suggested and saved routes for one workbench. Its caller
// serializes use. The configuration lock prevents a second workbench from
// allocating a competing root or updating the same project index.
type Location struct {
	home      *os.Root
	directory string
	lock      *filelock.Lock
	offer     string
	ref       string
	saved     *locationSelection
}

type locationSelection struct {
	Name       string `json:"name"`
	CustomName string `json:"custom_name,omitempty"`
	Ref        string `json:"ref"`
	CommandID  string `json:"command_id"`
	Digest     string `json:"digest"`
	Identity   string `json:"identity"`
}

// OpenLocation loads the owner's route without creating a project or its parent.
func OpenLocation(ctx context.Context) (_ *Location, err error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, errors.New("无法确定本机用户目录")
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return nil, errors.New("无法核对本机用户目录")
	}
	dir, err := locationDirectory()
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, errors.New("无法打开本机用户目录")
	}
	loc := &Location{home: root, directory: dir}
	defer func() {
		if err != nil {
			loc.Close()
		}
	}()
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	loc.lock, err = filelock.AcquireExclusive(lockCtx, filepath.Join(dir, "location.lock"))
	if err != nil {
		return nil, errors.New("无法锁定工程位置，请检查是否已有本机工作台打开")
	}
	loc.saved, err = readLocation(dir)
	if err != nil {
		return nil, err
	}
	if loc.saved == nil {
		err = loc.suggest()
	}
	return loc, err
}

func (loc *Location) Close() {
	_ = loc.lock.Close()
	_ = loc.home.Close()
}

func (loc *Location) Directory() string { return loc.directory }

func (loc *Location) View() uiprotocol.WebProjectLocation {
	if loc.saved != nil {
		return uiprotocol.WebProjectLocation{
			State: uiprotocol.WebProjectLocationSaved, Label: "~/" + loc.saved.Name,
			Reason: "沿用你确认的本机工程位置。", Ref: loc.saved.Ref,
		}
	}
	reason := "在你的用户目录下新建专用文件夹，便于查找和复用。"
	if loc.offer != defaultName {
		reason = "默认文件夹名称已被占用，建议在你的用户目录下新建此文件夹。"
	}
	return uiprotocol.WebProjectLocation{
		State: uiprotocol.WebProjectLocationSuggested, Label: "~/" + loc.offer, Reason: reason, Ref: loc.ref,
	}
}

func (loc *Location) suggest() error {
	for number := 1; number <= 10000; number++ {
		name := defaultName
		if number != 1 {
			name = fmt.Sprintf("%s-%d", defaultName, number)
		}
		_, err := loc.home.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			loc.offer, loc.ref = name, randomLocationRef()
			return nil
		}
		if err != nil {
			return errors.New("无法核对建议的工程位置")
		}
	}
	return errors.New("无法找到可用的默认工程文件夹名称")
}

// Confirm accepts the current offer or a new direct child of HOME. Once saved,
// only a retry of the same first command can include location fields.
func (loc *Location) Confirm(ctx context.Context, ref, name, command, digest string) error {
	if loc.saved != nil {
		firstCommand := command == loc.saved.CommandID && digest == loc.saved.Digest
		if (command == loc.saved.CommandID && !firstCommand) ||
			((ref != "" || name != "") && (!firstCommand || ref != loc.saved.Ref || name != loc.saved.CustomName)) {
			return ErrLocationConflict
		}
		return nil
	}
	switch {
	case ref == "":
		return ErrLocationRequired
	case ref != loc.ref:
		return ErrLocationConflict
	case name != "" && !validLocationName(name):
		return ErrLocationName
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	selected := name
	if selected == "" {
		selected = loc.offer
	}
	if err := checkLocationPath(loc.home); err != nil {
		return err
	}
	if err := loc.home.Mkdir(selected, 0o700); errors.Is(err, os.ErrExist) {
		if selected == loc.offer {
			if err := loc.suggest(); err != nil {
				return err
			}
		}
		return ErrLocationConflict
	} else if err != nil {
		return err
	}

	root, err := loc.home.OpenRoot(selected)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := checkLocationPath(root); err != nil {
		return err
	}
	id, err := locationIdentity(root)
	if err != nil {
		return err
	}
	saved := locationSelection{Name: selected, CustomName: name, Ref: ref, CommandID: command, Digest: digest, Identity: id}
	if err := writeLocationMarker(root, saved.Ref); err != nil {
		return err
	}
	published := false
	defer func() {
		if !published && checkLocationPath(root) == nil && checkLocationMarker(root, saved.Ref) == nil {
			// Remove only this attempt's marker and only an empty directory.
			if root.Remove(locationMarker) == nil {
				_ = loc.home.Remove(selected)
			}
		}
	}()
	if err := errors.Join(filelock.SyncDir(root.Name()), filelock.SyncDir(loc.home.Name())); err != nil {
		return err
	}
	published, err = writeLocation(loc.directory, saved)
	if published {
		loc.saved = &saved
	}
	return err
}

// OpenSavedRoot returns the exact confirmed directory after checking its on-disk
// identity and marker. An invalid saved choice is never treated as a fresh offer.
func (loc *Location) OpenSavedRoot() (*os.Root, error) {
	if loc.saved == nil {
		return nil, nil
	}
	if err := checkLocationPath(loc.home); err != nil {
		return nil, err
	}
	root, err := loc.home.OpenRoot(loc.saved.Name)
	if err != nil {
		return nil, errors.New("已保存的工程父目录无法核验")
	}
	if id, err := locationIdentity(root); err != nil || id != loc.saved.Identity ||
		checkLocationPath(root) != nil || checkLocationMarker(root, loc.saved.Ref) != nil {
		root.Close()
		return nil, errors.New("已保存的工程父目录无法核验")
	}
	return root, nil
}

func checkLocationPath(root *os.Root) error {
	path, err := os.Lstat(root.Name())
	if err != nil || !path.IsDir() {
		return errors.New("已选位置无法核验")
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(path, actual) {
		return errors.New("已选位置已被替换")
	}
	return nil
}

func validLocationName(name string) bool {
	return name != "" && len(name) <= 120 && strings.TrimSpace(name) == name &&
		!strings.HasPrefix(name, ".") && !strings.HasSuffix(name, ".") && filepath.IsLocal(name) &&
		!strings.ContainsAny(name, `/\:*?"<>|`) && !strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar
	})
}

func randomLocationRef() string {
	var ref [16]byte
	_, _ = rand.Read(ref[:])
	return hex.EncodeToString(ref[:])
}
