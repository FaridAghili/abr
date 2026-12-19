package host

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"abr/internal/config"
)

// assetBatch files share one Brotli process, which avoids one
// runuser/setpriv process per asset and still spreads them over the CPUs.
const assetBatch = 16

// compressAssets creates Brotli files beside built assets as the app user.
// Files that from, the code that served before, has unchanged are copied with
// their compressed version, since best quality takes long.
func (h Host) compressAssets(a config.App, environment map[string]string, from string) error {
	suffix := "public/build/assets"
	if a.Type == "nuxt" {
		suffix = ".output/public/_nuxt"
	}
	directory := h.path(filepath.Join(a.Directory, suffix))
	if h.DryRun {
		h.say("Would generate Brotli sidecars for built assets under %s as %s, reusing those of unchanged files", directory, a.User)
		return nil
	}
	resolved, err := filepath.EvalSymlinks(directory)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if resolved != directory {
		return fmt.Errorf("build assets directory must not contain symlinks")
	}
	previous := ""
	if from != "" && from != a.Directory {
		path := h.path(filepath.Join(from, suffix))
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved == path {
			previous = path
		}
	}
	var compress, reuse []string
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		switch filepath.Ext(path) {
		case ".js", ".css", ".svg", ".json", ".wasm":
		default:
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Size() < 512 {
			return nil
		}
		if info, err := os.Lstat(path + ".br"); err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("compressed asset must not be a symlink/nonregular file")
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		if previous != "" && compressedBefore(path, filepath.Join(previous, relative)) {
			reuse = append(reuse, "./"+relative+".br")
		} else {
			compress = append(compress, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	source := a
	source.Directory = previous
	for len(reuse) > 0 {
		n := min(len(reuse), 64)
		args := append([]string{"--parents", "--no-dereference", "--preserve=mode,timestamps", "--target-directory=" + directory, "--"}, reuse[:n]...)
		if _, err := h.asUser(source, environment, false, "cp", args...); err != nil {
			return err
		}
		reuse = reuse[n:]
	}
	return h.brotli(a, environment, compress)
}

// compressedBefore reports whether the previous release holds the same file
// with a compressed version.
func compressedBefore(path, previous string) bool {
	if info, err := os.Lstat(previous + ".br"); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	before, err := readProjectFile(previous, maxCommandOutput)
	if err != nil {
		return false
	}
	now, err := readProjectFile(path, maxCommandOutput)
	return err == nil && bytes.Equal(before, now)
}

// brotli compresses files in batches, on up to half of the CPUs.
func (h Host) brotli(a config.App, environment map[string]string, files []string) error {
	if h.Output != nil {
		h.Output = &synchronizedWriter{w: h.Output}
	}
	var batches [][]string
	for len(files) > 0 {
		n := min(len(files), assetBatch)
		batches = append(batches, files[:n])
		files = files[n:]
	}
	var mu sync.Mutex
	var failures []error
	// take returns the next batch, or none once one failed.
	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		if len(failures) > 0 || len(batches) == 0 {
			return nil
		}
		batch := batches[0]
		batches = batches[1:]
		return batch
	}
	var group sync.WaitGroup
	for range min(len(batches), max(1, min(4, runtime.NumCPU()/2))) {
		group.Go(func() {
			for batch := take(); batch != nil; batch = take() {
				// Best quality costs nothing at request time, and low priority
				// leaves CPU to the apps that serve meanwhile.
				args := append([]string{"-n", "10", "/usr/bin/brotli", "--force", "--quality=11", "--lgwin=24", "--"}, batch...)
				if _, err := h.asUser(a, environment, false, "nice", args...); err != nil {
					mu.Lock()
					failures = append(failures, err)
					mu.Unlock()
				}
			}
		})
	}
	group.Wait()
	return errors.Join(failures...)
}
