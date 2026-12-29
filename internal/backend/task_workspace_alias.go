package backend

import "os"

type taskWorkspaceAlias struct {
	path string
	info os.FileInfo
}

// workspaceAliasCurrent 防止本次后台启动后被换目标的软链复用已有工程授权。
func (t *taskService) workspaceAliasCurrent(workspace *TaskWorkspace) bool {
	alias, configured := t.workspaceAliases[workspace.Ref]
	if !configured {
		return true
	}
	if cleanRealPath(alias.path) != workspace.Root {
		return false
	}
	info, err := os.Stat(workspace.Root)
	return err == nil && os.SameFile(alias.info, info)
}
