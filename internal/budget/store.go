package budget

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"

	"teda/internal/filelock"
)

const maxSettingsBytes = 16 << 10

// Store 将设置保存在单独 JSON 文件中，更新使用跨进程锁、修订比较和原子替换。
type Store struct {
	path string
}

// DefaultPath 返回 os.UserConfigDir()/teda/budget.json。
func DefaultPath() (string, error) {
	root, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "teda", "budget.json"), nil
}

// Open 创建设置存储访问器；path 为空时使用 DefaultPath，此操作不创建文件。
func Open(path string) (*Store, error) {
	if path == "" {
		var err error
		if path, err = DefaultPath(); err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return &Store{path: abs}, nil
}

// Get 返回当前设置；文件不存在时返回关闭状态的默认值。
func (s *Store) Get(ctx context.Context) (Settings, error) {
	if err := ctx.Err(); err != nil {
		return Settings{}, err
	}
	return s.read()
}

// Update 用 next.Revision 比较当前修订后保存 next，并返回递增后的设置。
// 同值同修订直接返回当前值，不改写文件。
func (s *Store) Update(ctx context.Context, next Settings) (Settings, error) {
	if next.OutputTokens == 0 {
		next.OutputTokens = DefaultOutputTokens
	}
	if err := next.Validate(); err != nil {
		return Settings{}, err
	}
	if err := ctx.Err(); err != nil {
		return Settings{}, err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Settings{}, err
	}
	lock, err := filelock.AcquireExclusive(ctx, s.path+".lock")
	if err != nil {
		return Settings{}, err
	}
	defer lock.Close()

	current, err := s.read()
	if err != nil {
		return Settings{}, err
	}
	if next.Revision != current.Revision {
		return Settings{}, ErrRevisionMismatch
	}
	if next == current {
		return current, nil
	}
	if current.Revision == math.MaxUint64 {
		return Settings{}, ErrOverflow
	}
	next.Revision++
	if err := s.write(ctx, next); err != nil {
		return Settings{}, err
	}
	return next, nil
}

func (s *Store) read() (Settings, error) {
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return Settings{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSettingsBytes {
		return Settings{}, ErrInvalidSettings
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return Settings{}, err
	}
	var settings Settings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&settings); err != nil {
		return Settings{}, ErrInvalidSettings
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Settings{}, ErrInvalidSettings
	}
	if err := settings.Validate(); err != nil {
		return Settings{}, err
	}
	return settings, nil
}

func (s *Store) write(ctx context.Context, settings Settings) error {
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	file, err := os.CreateTemp(filepath.Dir(s.path), ".budget-*.tmp")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	if _, err = file.Write(raw); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(temp, s.path); err != nil {
		return err
	}
	return filelock.SyncDir(filepath.Dir(s.path))
}
