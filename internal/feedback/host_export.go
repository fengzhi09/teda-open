package feedback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
)

// ExportHost writes four private CSV files into a new directory outside all registered roots.
func ExportHost(ctx context.Context, registration, output string, opts ExportOptions) (int, error) {
	if !tokens(registration, opts.Batch) || opts.Location == nil {
		return 0, ErrInvalid
	}
	path := os.Getenv(HostConfigEnv)
	reg, roots, err := findHost(ctx, path, HostIdentity{}, registration)
	if err != nil {
		return 0, err
	}
	if !reg.Read {
		return 0, ErrDenied
	}
	if err := checkExportPath(output, path, roots); err != nil {
		return 0, err
	}
	store, err := openGrant(ctx, path, HostIdentity{}, reg, Read)
	if err != nil {
		return 0, err
	}
	defer store.Close()
	csv, err := store.Export(ctx, opts)
	if err != nil {
		if errors.Is(err, ErrDenied) {
			return 0, ErrDenied
		}
		return 0, ErrInvalid
	}

	current, roots, err := findHost(ctx, path, HostIdentity{}, registration)
	if err != nil || !reflect.DeepEqual(current, reg) {
		return 0, ErrDenied
	}
	if err := checkExportPath(output, path, roots); err != nil {
		return 0, err
	}
	parent, err := os.OpenRoot(filepath.Dir(output))
	if err != nil {
		return 0, ErrInvalid
	}
	defer parent.Close()
	name := filepath.Base(output)
	if err := parent.Mkdir(name, 0700); err != nil {
		return 0, ErrDenied
	}
	complete := false
	defer func() {
		if !complete {
			_ = parent.RemoveAll(name)
		}
	}()
	for _, file := range []struct {
		name string
		data []byte
	}{
		{"points.csv", csv.Points}, {"asks.csv", csv.Asks}, {"links.csv", csv.Links}, {"updates.csv", csv.Updates},
	} {
		if err := writeExportFile(parent, filepath.Join(name, file.name), file.data); err != nil {
			return 0, ErrInvalid
		}
	}
	current, roots, err = findHost(ctx, path, HostIdentity{}, registration)
	if err != nil || !reflect.DeepEqual(current, reg) || !exportOutsideRoots(output, path, roots) {
		return 0, ErrDenied
	}
	complete = true
	return csv.UnprojectedDelegations, nil
}

func checkExportPath(output, config string, roots []string) error {
	if !exportOutsideRoots(output, config, roots) {
		return ErrDenied
	}
	return absentDirectory(output)
}

func exportOutsideRoots(output, config string, roots []string) bool {
	if pathsOverlap(output, filepath.Dir(config)) {
		return false
	}
	for _, root := range roots {
		if pathsOverlap(output, root) {
			return false
		}
	}
	return true
}

func writeExportFile(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}
