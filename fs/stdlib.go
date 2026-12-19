package fs

// Self-contained Python standard library.
//
// stdlib.zip is a trimmed CPython Lib/ tree (no test suites, idlelib, tkinter,
// distutils, ...) embedded into this module so an embedding application does
// not have to ship the Lib/ directory alongside its binary. The library
// default serves it from memory (NewStdlibMemFS, what a nil python.Config.FS
// gets); ExtractStdlib is the host-filesystem alternative: it unpacks the tree
// onto the host filesystem, once per user rather than once per process, and
// returns that path, suitable for python.Config.StdlibDir when the FS is a
// host backend (NewHostFS).

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

//go:embed stdlib.zip
var stdlibZip []byte

// NewStdlibMemFS returns an in-memory filesystem pre-loaded with the embedded
// Python standard library at the root, ready to back a Python instance. It is
// what a nil python.Config.FS defaults to; build one explicitly to add files
// of your own before python.New:
//
//	fsys, _ := fs.NewStdlibMemFS()
//	fsys.WriteFile("app.py", src, 0o644)
//	p, _ := python.New(python.Config{FS: fsys}) // StdlibDir defaults to "/"
//
// Each call returns an independent FS, so instances built from separate
// NewStdlibMemFS() values share no filesystem state.
func NewStdlibMemFS() (*MemFS, error) {
	entries, err := loadStdlibEntries()
	if err != nil {
		return nil, err
	}
	fsys := NewMemFS()
	for _, e := range entries {
		if e.dir {
			if err := fsys.MkdirAll(e.name, 0o755); err != nil {
				return nil, err
			}
			continue
		}
		// WriteFile copies the bytes, so every MemFS owns its files and the
		// shared decompressed cache is never written through.
		if err := fsys.WriteFile(e.name, e.data, 0o644); err != nil {
			return nil, err
		}
	}
	return fsys, nil
}

// stdlibEntry is one decompressed member of stdlib.zip.
type stdlibEntry struct {
	name string
	dir  bool
	data []byte
}

var (
	stdlibEntriesOnce sync.Once
	stdlibEntries     []stdlibEntry
	stdlibEntriesErr  error
)

// loadStdlibEntries inflates stdlib.zip once per process. Every instance
// built on the default filesystem needs the whole tree, and inflating it per
// instance dominated New (tens of milliseconds); populating a MemFS from the
// cached bytes is a fraction of that.
func loadStdlibEntries() ([]stdlibEntry, error) {
	stdlibEntriesOnce.Do(func() {
		zr, err := zip.NewReader(bytes.NewReader(stdlibZip), int64(len(stdlibZip)))
		if err != nil {
			stdlibEntriesErr = fmt.Errorf("open embedded stdlib: %w", err)
			return
		}
		entries := make([]stdlibEntry, 0, len(zr.File))
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				entries = append(entries, stdlibEntry{name: f.Name, dir: true})
				continue
			}
			rc, err := f.Open()
			if err != nil {
				stdlibEntriesErr = err
				return
			}
			var buf bytes.Buffer
			if _, err := buf.ReadFrom(rc); err != nil {
				rc.Close()
				stdlibEntriesErr = err
				return
			}
			rc.Close()
			entries = append(entries, stdlibEntry{name: f.Name, data: buf.Bytes()})
		}
		stdlibEntries = entries
	})
	return stdlibEntries, stdlibEntriesErr
}

var (
	stdlibOnce sync.Once
	stdlibPath string
	stdlibErr  error
)

// ExtractStdlib returns a host directory holding the embedded standard
// library. With a host backend (NewHostFS) it is the value to pass as
// python.Config.StdlibDir.
//
// The library is unpacked once into the user's cache directory
// (os.UserCacheDir), under a name derived from its content, and every later
// process and every later call reuses that directory. A go-python version
// with a different library gets a directory of its own. The directory is
// shared: treat it as read-only. When the user cache directory cannot be
// used (HOME is not set, say), the library is unpacked into a new temporary
// directory, once per process.
func ExtractStdlib() (string, error) {
	stdlibOnce.Do(func() {
		stdlibPath, stdlibErr = cachedStdlib()
	})
	return stdlibPath, stdlibErr
}

// cachedStdlib returns the shared copy of the library in the user cache
// directory, unpacking it when this is the first process to need it, or a
// new temporary copy when the cache cannot be used.
func cachedStdlib() (string, error) {
	if cache, err := os.UserCacheDir(); err == nil {
		if dir, err := stdlibInCache(filepath.Join(cache, "go-python")); err == nil {
			return dir, nil
		}
	}
	return extractStdlibTo("")
}

// stdlibInCache returns the library's directory under root, creating it when
// absent. The directory only ever exists complete: it is unpacked under a
// temporary name next to its final one and renamed into place, so processes
// racing to create it all end up on one whole copy.
func stdlibInCache(root string) (string, error) {
	sum, err := stdlibDigest(stdlibZip)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "stdlib-"+hex.EncodeToString(sum[:16]))
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	tmp, err := extractStdlibTo(root)
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		// Another process put its copy in place first; use that one.
		rmErr := os.RemoveAll(tmp)
		if _, statErr := os.Stat(dir); statErr != nil {
			return "", errors.Join(err, rmErr, statErr)
		}
	}
	return dir, nil
}

// stdlibDigest names the content of the library archive lib: a SHA-256 of
// what the archive's central directory records of each entry, in its order
// (its name, whether it is a directory, its uncompressed size and the CRC-32
// of its content). It reads the directory alone, not the whole archive, so
// that naming the cached copy stays cheap at every process start.
func stdlibDigest(lib []byte) ([sha256.Size]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(lib), int64(len(lib)))
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("open embedded stdlib: %w", err)
	}
	h := sha256.New()
	var rec [13]byte
	for _, f := range zr.File {
		binary.LittleEndian.PutUint64(rec[0:8], uint64(len(f.Name)))
		h.Write(rec[:8])
		io.WriteString(h, f.Name)
		rec[0] = 0
		if f.FileInfo().IsDir() {
			rec[0] = 1
		}
		binary.LittleEndian.PutUint64(rec[1:9], f.UncompressedSize64)
		binary.LittleEndian.PutUint32(rec[9:13], f.CRC32)
		h.Write(rec[:])
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum, nil
}

// extractStdlibTo unpacks the embedded zip into a new directory under parent
// (os.MkdirTemp default when empty) and returns it. A failed unpack leaves
// no directory behind.
func extractStdlibTo(parent string) (string, error) {
	dir, err := os.MkdirTemp(parent, "go-python-stdlib-")
	if err != nil {
		return "", err
	}
	if err := unpackStdlib(dir); err != nil {
		return "", errors.Join(err, os.RemoveAll(dir))
	}
	return dir, nil
}

// unpackStdlib writes the files of the embedded zip under dir.
func unpackStdlib(dir string) error {
	zr, err := zip.NewReader(bytes.NewReader(stdlibZip), int64(len(stdlibZip)))
	if err != nil {
		return fmt.Errorf("open embedded stdlib: %w", err)
	}
	for _, f := range zr.File {
		// Guard against zip-slip: the cleaned target must stay under dir.
		target := filepath.Join(dir, f.Name)
		if !strings.HasPrefix(target, filepath.Clean(dir)+string(os.PathSeparator)) && target != filepath.Clean(dir) {
			return fmt.Errorf("illegal path in stdlib zip: %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := extractStdlibFile(f, target); err != nil {
			return err
		}
	}
	return nil
}

func extractStdlibFile(f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
