package backupplan

import (
	"io"
	"os"
)

// File is the subset of *os.File the package writes through.
type File interface {
	io.Writer
	Sync() error
	Close() error
}

// Ops is the filesystem seam. Production uses OSOps; tests wrap it to inject
// ENOSPC, partial renames and journal interruption.
type Ops struct {
	OpenFile  func(name string, flag int, perm os.FileMode) (File, error)
	Rename    func(oldpath, newpath string) error
	RemoveAll func(path string) error
}

// OSOps returns the real filesystem operations.
func OSOps() Ops {
	return Ops{
		OpenFile: func(name string, flag int, perm os.FileMode) (File, error) {
			return os.OpenFile(name, flag, perm)
		},
		Rename:    os.Rename,
		RemoveAll: os.RemoveAll,
	}
}
