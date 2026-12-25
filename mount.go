package main

import (
	"bufio"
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

// space is what an ordinary user can still write to the file system of dir, and the size of its blocks.
func space(dir string) (free, block int64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), int64(stat.Bsize), nil
}

// size is the total size of the files below dir.
func size(dir string) (total int64) {
	filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
