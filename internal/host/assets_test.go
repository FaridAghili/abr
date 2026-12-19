package host

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestAssetCompressionBatchesFilesAndStopsOnFailure(t *testing.T) {
	h, runner, _, a := fixture(t)
	directory := filepath.Join(a.Directory, "public/build/assets")
	if err := os.MkdirAll(directory, 0755); err != nil {
		t.Fatal(err)
	}
	for i := range 130 {
		path := filepath.Join(directory, fmt.Sprintf("asset-%03d.js", i))
		if err := os.WriteFile(path, []byte(strings.Repeat("x", 512)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.compressAssets(a, nil, ""); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 9 {
		t.Fatalf("expected nine batches, got %d", len(runner.calls))
	}
	count := 0
	for _, c := range runner.calls {
		index := slices.Index(c.Args, "--quality=11")
		paths := c.Args[index+3:]
		if len(paths) > assetBatch || c.Name != "runuser" || c.Args[1] != a.User || !slices.Contains(c.Args, "nice") || !slices.Contains(c.Args, "/usr/bin/brotli") {
			t.Fatal("unsafe compression batch", c)
		}
		count += len(paths)
	}
	if count != 130 {
		t.Fatal("assets skipped or duplicated", count)
	}
	runner.calls = nil
	runner.fail = func(Command) error { return testExit(1) }
	if err := h.compressAssets(a, nil, ""); err == nil || len(runner.calls) > 4 {
		t.Fatal("continued after batch failure", err)
	}
}

func TestAssetCompressionRunsAsAppAndSkipsUnsafeFiles(t *testing.T) {
	h, runner, _, a := fixture(t)
	directory := filepath.Join(a.Directory, "public/build/assets")
	os.MkdirAll(directory, 0755)
	path := filepath.Join(directory, "app-a1b2c3d4.js")
	os.WriteFile(path, []byte(strings.Repeat("x", 1024)), 0644)
	os.WriteFile(filepath.Join(directory, "small.css"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(directory, "private.php"), []byte(strings.Repeat("x", 1024)), 0644)
	os.Symlink(path, filepath.Join(directory, "link.js"))
	if err := h.compressAssets(a, nil, ""); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Fatal("compressed unexpected files", runner.calls)
	}
	command := runner.calls[0]
	if command.Name != "runuser" || !slices.Contains(command.Args, a.User) || !slices.Contains(command.Args, "/usr/bin/brotli") || command.Args[len(command.Args)-1] != path {
		t.Fatal("compression escaped app user", command)
	}
	os.Symlink(filepath.Join(a.Directory, ".env"), path+".br")
	if err := h.compressAssets(a, nil, ""); err == nil {
		t.Fatal("compressed sidecar symlink accepted")
	}
	os.RemoveAll(directory)
	os.Symlink(filepath.Join(a.Directory, "public"), directory)
	if err := h.compressAssets(a, nil, ""); err == nil {
		t.Fatal("asset directory symlink accepted")
	}
}

func TestAssetCompressionReusesUnchangedFiles(t *testing.T) {
	h, _, _, a := fixture(t)
	var mu sync.Mutex
	var calls []Command
	h.Runner = transferRunner{func(c Command) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, c)
		return nil, nil
	}}
	from := filepath.Join(a.Directory, "releases/old")
	build := a
	build.Directory = filepath.Join(a.Directory, "releases/new")
	write := func(directory, name, data string) {
		t.Helper()
		path := filepath.Join(directory, "public/build/assets", name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	same, changed := strings.Repeat("s", 600), strings.Repeat("c", 600)
	for _, name := range []string{"same.js", "fonts/same.css", "uncompressed.js"} {
		write(from, name, same)
		write(build.Directory, name, same)
	}
	write(from, "changed.js", same)
	write(build.Directory, "changed.js", changed)
	write(build.Directory, "new.js", changed)
	for _, name := range []string{"same.js.br", "fonts/same.css.br", "changed.js.br"} {
		write(from, name, "compressed")
	}
	if err := h.compressAssets(build, nil, from); err != nil {
		t.Fatal(err)
	}
	var copied, compressed []string
	for _, c := range calls {
		args := c.Args[slices.Index(c.Args, "--no-new-privs")+2:]
		names := args[slices.Index(args, "--")+1:]
		if i := slices.Index(c.Args, "cp"); i >= 0 {
			if c.Dir != filepath.Join(from, "public/build/assets") || !slices.Contains(c.Args, "--target-directory="+filepath.Join(build.Directory, "public/build/assets")) || c.Args[1] != a.User {
				t.Fatal("unsafe copy", c)
			}
			for _, name := range names {
				if strings.HasSuffix(name, ".br") {
					copied = append(copied, name)
				}
			}
			continue
		}
		for _, name := range names {
			if strings.HasSuffix(name, ".js") || strings.HasSuffix(name, ".css") {
				compressed = append(compressed, filepath.Base(name))
			}
		}
	}
	slices.Sort(copied)
	slices.Sort(compressed)
	if !slices.Equal(copied, []string{"./fonts/same.css.br", "./same.js.br"}) || !slices.Equal(compressed, []string{"changed.js", "new.js", "uncompressed.js"}) {
		t.Fatalf("copied %v, compressed %v", copied, compressed)
	}
}
