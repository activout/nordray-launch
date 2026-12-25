package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	isCommit = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`).MatchString
	isOurs   = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})(\.tmp)?$`).MatchString
)

// releases are the uploads on the volume: releases/<commit>, and releases/current naming the one to run.
// The empty release is the one in the image.
type releases struct{ c *config }

func (r releases) root() string   { return filepath.Join(r.c.data, "releases") }
func (r releases) marker() string { return filepath.Join(r.root(), "current") }

func (r releases) path(release string) string {
	if release == "" {
		return r.c.bundled
	}
	return filepath.Join(r.root(), release)
}

// recorded is the release that the marker names, if it was uploaded to this image.
func (r releases) recorded() string {
	text, err := os.ReadFile(r.marker())
	if err != nil {
		return ""
	}
	release, image, _ := strings.Cut(string(text), "\n")
	if image != r.c.image || !isCommit(release) {
		return ""
	}
	return release
}

// current is the uploaded release to run. An image other than the one it was uploaded to wins. Whatever else is left,
// also of an upload that was interrupted, is removed.
func (r releases) current() string {
	release := r.recorded()
	if release != "" && r.complete(r.path(release)) != nil {
		release = ""
	}
	if release == "" {
		os.Remove(r.marker())
	}
	r.prune(release)
	return release
}

func (r releases) complete(dir string) error {
	info, err := os.Stat(filepath.Join(dir, r.c.require))
	if err != nil || (r.c.require != "" && !info.Mode().IsRegular()) {
		return fmt.Errorf("the release has no %s", r.c.require)
	}
	return nil
}

// extract unpacks an uploaded .tar.gz as a release.
func (r releases) extract(release string, body io.Reader) (err error) {
	temporary := r.path(release) + ".tmp"
	if err := os.RemoveAll(temporary); err != nil {
		return err
	}
	if err := os.MkdirAll(temporary, 0o755); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(temporary)
		}
	}()
	if err := untar(temporary, body, r.c.maxBytes, r.c.minFree); err != nil {
		return err
	}
	if err := r.complete(temporary); err != nil {
		return err
	}
	if err := os.RemoveAll(r.path(release)); err != nil {
		return err
	}
	return os.Rename(temporary, r.path(release))
}

// untar writes through os.Root, so no name or link in the archive reaches outside dir. It stops while minFree bytes are
// left on the volume: the running app writes there too.
func untar(dir string, body io.Reader, maxBytes, minFree int64) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	unzipped, err := gzip.NewReader(body)
	if err != nil {
		return err
	}
	archive := tar.NewReader(unzipped)
	for {
		h, err := archive.Next()
		if errors.Is(err, io.EOF) {
			// The rest holds the checksum, which shows a damaged upload.
			_, err = io.Copy(io.Discard, io.LimitReader(unzipped, maxBytes))
			return err
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := path.Clean(h.Name)
		if name == "." {
			continue
		}
		if free, block, err := space(dir); err != nil {
			return err
		} else if free-footprint(name, h.Size, block) < minFree {
			return fmt.Errorf("the volume is too full: %d MB free, of which LAUNCH_MIN_FREE keeps %d MB for the app",
				free/1_000_000, minFree/1_000_000)
		}
		if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o755)
		case tar.TypeSymlink:
			err = root.Symlink(h.Linkname, name)
		case tar.TypeLink:
			err = root.Link(path.Clean(h.Linkname), name)
		case tar.TypeReg:
			if maxBytes -= h.Size; maxBytes < 0 {
				return errors.New("the unpacked release is larger than LAUNCH_MAX_BYTES")
			}
			err = writeFile(root, name, h.FileInfo().Mode().Perm()|0o600, archive)
		default:
			err = fmt.Errorf("unsupported entry type %q for %s", h.Typeflag, name)
		}
		if err != nil {
			return err
		}
	}
}

// footprint is about the most that an entry takes on the volume: whole blocks for its content, and one each for itself
// and the directories above it, which may be new.
func footprint(name string, size, block int64) int64 {
	return ((size+block-1)/block + 1 + int64(strings.Count(name, "/"))) * block
}

func writeFile(root *os.Root, name string, mode fs.FileMode, content io.Reader) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// keep records release as the one to run and removes the others.
func (r releases) keep(release string) error {
	temporary := r.marker() + ".tmp"
	if err := os.WriteFile(temporary, []byte(release+"\n"+r.c.image), 0o644); err != nil {
		os.Remove(temporary)
		return err
	}
	if err := os.Rename(temporary, r.marker()); err != nil {
		return err
	}
	r.prune(release)
	return nil
}

// prune removes the releases that are not named. It touches only names it could have created: an app may use the same
// directory on the volume.
func (r releases) prune(keep ...string) {
	entries, _ := os.ReadDir(r.root())
next:
	for _, e := range entries {
		for _, k := range keep {
			if e.Name() == k {
				continue next
			}
		}
		if e.IsDir() && isOurs(e.Name()) {
			os.RemoveAll(filepath.Join(r.root(), e.Name()))
		}
	}
}

func (r releases) remove(release string) { os.RemoveAll(r.path(release)) }
