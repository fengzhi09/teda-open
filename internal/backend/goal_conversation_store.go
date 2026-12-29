package backend

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"teda/internal/filelock"
	"teda/internal/uiprotocol"
)

const goalTurnLedgerLimit = 32 << 20

const (
	goalTurnPending     = "pending"
	goalTurnComplete    = "completed"
	goalTurnFailed      = "failed"
	goalTurnUnconfirmed = "unconfirmed"
)

type goalTurnRecord struct {
	uiprotocol.GoalConversationTurn
	OfferScope string `json:"offer_scope,omitempty"`
	Scope      string `json:"scope"`
	Digest     string `json:"digest"`
	Instance   string `json:"instance"`
}

func (s *Service) goalTurnLocation(goalID string) (string, string) {
	dir := filepath.Join(s.boardStateBaseDir(), "goal-conversations",
		shortHash("workspace-", s.boardWorkspaceID()+"\x00"+cleanRealPath(s.cfg.Workspace), 32))
	return dir, shortHash("goal-", goalID, 32)
}

func (s *Service) reserveLiveGoalTurn(goalID string) (*os.File, error) {
	dir, name := s.goalTurnLocation(goalID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".live"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.TryLockExclusive(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (s *Service) goalTurnLedger(goalID string, write bool, update func(*[]goalTurnRecord) error, release func() error) error {
	closeLive := func() error {
		if release == nil {
			return nil
		}
		releaseLive := release
		release = nil
		return releaseLive()
	}
	if release != nil {
		defer closeLive()
	}
	dir, name := s.goalTurnLocation(goalID)
	if write {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) && !write {
		empty := []goalTurnRecord{}
		return update(&empty)
	}
	if err != nil {
		return err
	}
	defer root.Close()

	flags := os.O_RDONLY
	if write {
		flags = os.O_CREATE | os.O_RDWR
	}
	lock, err := root.OpenFile(name+".lock", flags, 0o600)
	if errors.Is(err, os.ErrNotExist) && !write {
		empty := []goalTurnRecord{}
		return update(&empty)
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	if write {
		err = filelock.LockExclusive(lock)
	} else {
		err = filelock.LockShared(lock)
	}
	if err != nil {
		return err
	}
	var turns []goalTurnRecord
	const ext = ".json"
	main := filepath.Join(dir, name+ext)
	f, err := root.Open(name + ext)
	if err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(f, goalTurnLedgerLimit+1))
		_ = f.Close()
		if readErr != nil || len(raw) > goalTurnLedgerLimit || json.Unmarshal(raw, &turns) != nil {
			return errors.New("无法读取目标对话账本")
		}
		visitGoalTimes(main, turns, readMessageTimes(main).restore)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := update(&turns); err != nil || !write {
		return err
	}
	times := messageTimes{}
	visitGoalTimes(main, turns, times.detach)
	raw, err := json.Marshal(turns)
	if err != nil {
		return err
	}
	if len(raw) > goalTurnLedgerLimit {
		return errors.New("目标对话账本已达容量上限")
	}
	// Publish the terminal receipt only after releasing the live turn. The ledger
	// lock still prevents a new turn from being admitted until the write commits.
	if err := closeLive(); err != nil {
		return err
	}
	if err := writeChatHistoryAtomic(dir, name+ext, raw); err != nil {
		return err
	}
	times.save(main)
	return nil
}

func findGoalTurn(turns []goalTurnRecord, commandID string) int {
	return slices.IndexFunc(turns, func(r goalTurnRecord) bool { return r.CommandID == commandID })
}
