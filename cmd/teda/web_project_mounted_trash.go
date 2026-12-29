package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"teda/internal/uiprotocol"
)

type webMountedTrash struct {
	mu         sync.Mutex
	controller webProjectBinding
	order      []string
	projects   map[string]webMountedProject
	commands   map[string]webTrashCommand
}

type webMountedProject struct {
	deletedGoalCount *int
	binding          webProjectBinding
	folder           *os.Root
	deletedAt        *time.Time
}

func (m *webMountedTrash) add(project webMountedProject) {
	id := project.binding.info.ID
	if len(m.order) == 0 {
		m.controller = project.binding
		m.controller.info.ID = "mounted-trash-" + strings.TrimPrefix(id, "p-")
		m.controller.info.Label = "临时回收站"
		m.controller.info.Revision = 0
	}
	m.order = append(m.order, id)
	m.projects[id] = project
}

func (p webMountedProject) checkFolder() error {
	current, err := os.Lstat(p.binding.root)
	if err != nil || !current.IsDir() {
		return errors.New("explicitly mounted directory changed")
	}
	original, err := p.folder.Stat(".")
	if err != nil || !os.SameFile(current, original) {
		return errors.New("explicitly mounted directory changed")
	}
	return nil
}

func (m *webMountedTrash) entries() []webTrashEntry {
	entries := []webTrashEntry{}
	for _, id := range m.order {
		p := m.projects[id]
		if p.deletedAt != nil {
			entries = append(entries, webTrashEntry{ID: id, Label: p.binding.info.Label, Revision: p.binding.info.Revision, DeletedAt: *p.deletedAt, GoalCount: p.deletedGoalCount})
		}
	}
	return entries
}

func (h *webProjectsHandler) applyMountedTrash(ctx context.Context, in webTrashRequest) (uiprotocol.BoardReceipt, error) {
	var zero uiprotocol.BoardReceipt
	if in.Action != "delete_project" && in.Action != "restore_project" {
		return zero, errTrashInvalid
	}
	m := h.mounted
	deleted := in.Action == "delete_project"
	want := webTrashCommand{in.Action, in.TargetID, in.ExpectedRevision + 1}
	previous, replayed := m.commands[in.CommandID]
	receipt := uiprotocol.BoardReceipt{
		CommandID: in.CommandID, Operation: in.Action, TargetID: in.TargetID, Revision: want.Revision, Replayed: replayed,
	}
	if replayed {
		if want != previous {
			return zero, errTrashCommand
		}
		return receipt, nil
	}

	item, ok := m.projects[in.TargetID]
	if !ok {
		return zero, errTrashMissing
	}
	if item.binding.info.Revision != in.ExpectedRevision || (item.deletedAt != nil) == deleted {
		return zero, errTrashStale
	}
	p := item.binding
	if deleted {
		if !p.gate.TryLock() {
			return zero, errTrashBusy
		}
		defer p.gate.Unlock()
		count, err := p.checkRemoval(ctx)
		if err != nil {
			return zero, err
		}
		now := time.Now().UTC()
		item.deletedAt = &now
		item.deletedGoalCount = &count
	} else {
		if err := item.checkFolder(); err != nil {
			return zero, err
		}
		static, err := p.client.CheckWebStatic(ctx)
		if err != nil || !static.Available {
			return zero, errors.New("explicitly mounted backend is unavailable")
		}
		if err := item.checkFolder(); err != nil {
			return zero, err
		}
		p.gate = &sync.RWMutex{}
		item.deletedAt = nil
		item.deletedGoalCount = nil
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	p.info.Revision = want.Revision
	item.binding = p
	m.projects[in.TargetID] = item
	m.commands[in.CommandID] = want

	h.mu.Lock()
	defer h.mu.Unlock()
	if deleted {
		delete(h.projects, in.TargetID)
	} else {
		h.projects[in.TargetID] = p
	}
	h.info = h.info[:0]
	for _, id := range m.order {
		if active, found := h.projects[id]; found {
			h.info = append(h.info, active.info)
		}
	}
	return receipt, nil
}
