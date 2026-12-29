package backend

import (
	"context"
	"errors"

	"teda/internal/uiprotocol"
)

// PublicManagerCatalog returns declarations compiled into TEDA before a project is selected.
func PublicManagerCatalog(ctx context.Context, view uiprotocol.ManagerView) (uiprotocol.ManagersReadOut, error) {
	switch view {
	case uiprotocol.ManagerViewMCP:
		services, err := managerMCPCatalog(ctx)
		if err != nil {
			return uiprotocol.ManagersReadOut{}, err
		}
		return uiprotocol.ManagersReadOut{MCP: &uiprotocol.MCPInventory{
			Agents: []uiprotocol.MCPAgent{}, Services: services,
		}}, nil
	case uiprotocol.ManagerViewBSP:
		return uiprotocol.ManagersReadOut{BSP: &uiprotocol.BSPInventory{
			CatalogStatus: uiprotocol.BSPInventoryUninitialized, TargetsStatus: uiprotocol.BSPInventoryUninitialized,
			Presets: bspPresets(), Releases: []uiprotocol.BSPRelease{}, Bindings: []uiprotocol.BSPBinding{}, Targets: []uiprotocol.BSPTarget{},
		}}, nil
	default:
		return uiprotocol.ManagersReadOut{}, errors.New("管理器视图无效")
	}
}
