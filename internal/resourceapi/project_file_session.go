package resourceapi

import (
	"os"
	"sync"
	"time"
)

type projectFileSourceIdentity struct {
	root   os.FileInfo
	parent os.FileInfo
	file   os.FileInfo
}

func (s projectFileSourceIdentity) same(other projectFileSourceIdentity) bool {
	return os.SameFile(s.root, other.root) && os.SameFile(s.parent, other.parent) && os.SameFile(s.file, other.file)
}

type projectFileAccess struct {
	binding   Binding
	grantHash string
	source    projectFileSourceIdentity
	canWrite  bool
}

type projectFileSession struct {
	mu      sync.Mutex
	revoked bool
	access  map[string]projectFileAccess
}

func (d *Dispatcher) trackProjectFile(b Binding, g ProjectFileGrant, source projectFileSourceIdentity) error {
	if !d.projectFiles.TrackSession {
		return nil
	}
	s := &d.projectFileSession
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked {
		return projectFileSessionRevoked()
	}
	access := projectFileAccess{binding: b, grantHash: projectFileHash(g), source: source, canWrite: g.canWrite()}
	if previous, ok := s.access[g.ID]; ok && (previous.grantHash != access.grantHash ||
		!previous.source.same(source) || previous.canWrite != access.canWrite) {
		s.revoked = true
		return projectFileSessionRevoked()
	}
	if s.access == nil {
		s.access = make(map[string]projectFileAccess)
	}
	s.access[g.ID] = access
	return nil
}

// CheckProjectFileSession rechecks the grants and sources disclosed in this session.
func (d *Dispatcher) CheckProjectFileSession() error {
	s := &d.projectFileSession
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked {
		return projectFileSessionRevoked()
	}
	for id, access := range s.access {
		g, err := d.projectFileGrant(access.binding, id)
		if err != nil || access.grantHash != projectFileHash(g) || access.canWrite != g.canWrite() {
			s.revoked = true
			return projectFileSessionRevoked()
		}
		_, source, err := d.projectFileSource(access.binding, g)
		if err != nil || !access.source.same(source) || !time.Now().Before(g.ExpiresAt) || access.canWrite != g.canWrite() {
			s.revoked = true
			return projectFileSessionRevoked()
		}
	}
	return nil
}

func projectFileSessionRevoked() error {
	return NewProblem("AccessDenied", "项目文件授权或来源已失效，需重新建立会话。")
}
