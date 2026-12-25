package main

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// hasVolume tells whether dir is on a mounted volume.
func hasVolume(dir string) bool {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	defer f.Close()
	return mounted(f, dir)
}

// mounted looks for a mount at dir or at a parent of it. The root file system does not count: it is the container's
// own and is lost with it.
func mounted(mountinfo io.Reader, dir string) bool {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	points := map[string]bool{}
	for lines := bufio.NewScanner(mountinfo); lines.Scan(); {
		if fields := strings.Fields(lines.Text()); len(fields) > 4 {
			points[unescape.Replace(fields[4])] = true
		}
	}
	for d := filepath.Clean(dir); d != "/" && d != "."; d = filepath.Dir(d) {
		if points[d] {
			return true
		}
	}
	return false
}

// space is what an ordinary user can still write to the file system of dir, and the size of its blocks. The first upload
// creates dir, so until then its nearest existing parent answers.
func space(dir string) (free, block int64, err error) {
	var stat syscall.Statfs_t
	for err = syscall.Statfs(dir, &stat); errors.Is(err, fs.ErrNotExist) && dir != filepath.Dir(dir); {
		dir = filepath.Dir(dir)
		err = syscall.Statfs(dir, &stat)
	}
	if err != nil {
		return 0, 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), int64(stat.Bsize), nil
}

// size is about what a copy of dir takes in blocks of the given size: whole blocks for each file, and one for each
// directory or link.
func size(dir string, block int64) (total int64) {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved // WalkDir does not follow a link, not even the first.
	}
	filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		blocks := int64(1)
		if e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				blocks = (info.Size() + block - 1) / block
			}
		}
		total += blocks * block
		return nil
	})
	return total
}
