package resource

import (
	"context"
	"database/sql"
	"errors"
)

// VisibleSuiteDependencies filters manifest declarations by current package grants and exact registered revisions.
// Successful resolution still requires ResolveSuite to verify the files and business bindings.
func (s *Service) VisibleSuiteDependencies(ctx context.Context, caller Caller, dependencies []SuiteDependency) ([]SuiteDependency, error) {
	if err := requireWorkspace(caller); err != nil {
		return nil, err
	}
	var visible []SuiteDependency
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		for _, dep := range dependencies {
			ref := Ref{Source: dep.Source, PackageID: dep.Package, Revision: dep.Revision}
			err := checkSuitePackage(ctx, tx, caller, ref, nil)
			if errors.Is(err, ErrForbidden) || errors.Is(err, ErrDisabled) || errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			var exists bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM registered_revisions
				WHERE source = ? AND package_id = ? AND revision = ?)`, dep.Source, dep.Package, dep.Revision).Scan(&exists)
			if err != nil {
				return err
			}
			if exists {
				visible = append(visible, dep)
			}
		}
		return nil
	})
	return visible, err
}
