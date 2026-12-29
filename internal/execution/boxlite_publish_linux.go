//go:build linux

package execution

import (
	"os"

	"golang.org/x/sys/unix"
)

type boxliteDirectoryID struct {
	Device uint64
	Inode  uint64
}

type boxlitePublication struct {
	Work, Candidate  string
	Original, Export boxliteDirectoryID
}

func boxliteDirectory(path string) (boxliteDirectoryID, error) {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return boxliteDirectoryID{}, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return boxliteDirectoryID{}, &os.PathError{Op: "stat", Path: path, Err: unix.ENOTDIR}
	}
	return boxliteDirectoryID{Device: stat.Dev, Inode: stat.Ino}, nil
}

func prepareBoxLitePublication(work, candidate string) (*boxlitePublication, error) {
	original, err := boxliteDirectory(work)
	if err != nil {
		return nil, err
	}
	export, err := boxliteDirectory(candidate)
	if err != nil {
		return nil, err
	}
	return &boxlitePublication{Work: work, Candidate: candidate, Original: original, Export: export}, nil
}

func (p *boxlitePublication) exchanged() bool {
	if p == nil || p.Export == p.Original {
		return false
	}
	work, workErr := boxliteDirectory(p.Work)
	candidate, candidateErr := boxliteDirectory(p.Candidate)
	return workErr == nil && candidateErr == nil && work == p.Export && candidate == p.Original
}

func publishBoxLiteCandidate(work, candidate string) error {
	return unix.Renameat2(unix.AT_FDCWD, work, unix.AT_FDCWD, candidate, unix.RENAME_EXCHANGE)
}
