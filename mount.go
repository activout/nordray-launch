package main

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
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
