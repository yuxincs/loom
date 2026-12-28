package files

import (
	"errors"
	"log"
	"os"

	"golang.org/x/sys/unix"
)

const readFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK

// OpenAt opens a regular file or a directory without following a symlink
// in the final component. Traverse untrusted paths one component at a time.
func OpenAt(parent int, name string, directory bool) (*os.File, error) {
	flags := readFlags
	if directory {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat(parent, name, flags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	if !directory {
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			if err == nil {
				err = errors.New("expected regular file")
			}
			return nil, err
		}
	}
	return f, nil
}

func syncDir(dir string) error {
	f, err := OpenAt(unix.AT_FDCWD, dir, true)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func removeManagedFile(path string) error {
	err := unix.Unlink(path)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

// RemoveScratchDir cleans up temporary document files without logging private paths.
func RemoveScratchDir(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		log.Print("Could not remove temporary document files")
	}
}
