// Command panel-preview serves the web panel on this computer with made-up
// apps, usage and output, for working on its pages without a server:
//
//	go run ./cmd/panel-preview
//
// It signs you in automatically and changes nothing on this computer apart
// from a temporary state directory. Commands answer after delays like a
// real server's, so loading states can be seen; jobs print invented output.
// Run from the repository, it reads templates and CSS from
// internal/panel/web on every request: run scripts/panel-css.sh --watch
// alongside and refresh the browser to see changes. It is a development
// tool and is not part of abr's release.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"abr"
	"abr/internal/backup"
	"abr/internal/panel"
)

// latencyEnv passes -latency to the job processes the panel starts.
const latencyEnv = "ABR_PANEL_PREVIEW_LATENCY"

func main() {
	// The panel starts jobs as: panel-preview --state-dir DIR panel job ID.
	if len(os.Args) == 6 && os.Args[1] == "--state-dir" && os.Args[3] == "panel" && os.Args[4] == "job" {
		latency, _ := strconv.ParseFloat(os.Getenv(latencyEnv), 64)
		if err := panel.RunJob(os.Args[2], os.Args[5], demoJob{latency: latency}.run); err != nil {
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "panel-preview:", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8080", "address to serve on; 0.0.0.0:8080 lets a phone on this network open it")
	latency := flag.Float64("latency", 1, "multiplies the made-up delays of slow commands; 0 answers at once")
	state := flag.String("state", "", "state directory to keep between runs; a new temporary one by default")
	web := flag.String("web", "internal/panel/web", "templates and static files to read on every request; empty uses the copy built in")
	flag.Parse()
	var webFS fs.FS
	if *web != "" {
		if _, err := os.Stat(filepath.Join(*web, "templates")); err != nil {
			return fmt.Errorf("-web %s: %w; run from the repository or pass -web=\"\"", *web, err)
		}
		webFS = os.DirFS(*web)
	}

	dir := *state
	if dir == "" {
		temp, err := os.MkdirTemp("", "abr-panel-preview-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temp)
		dir = temp
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	configPath := filepath.Join(dir, "config.toml")
	if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(configPath, []byte(demoConfig), 0o600); err != nil {
			return err
		}
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	os.Setenv(latencyEnv, strconv.FormatFloat(*latency, 'f', -1, 64))

	backend := newDemoBackend(*latency)
	server, err := panel.New(panel.Options{
		Version: abr.Version, ConfigPath: configPath, StateDir: dir, AppsDir: filepath.Join(dir, "apps"),
		Executable: executable, BaseArgs: []string{"--state-dir", dir},
		Backend: backend, Web: webFS, Reload: webFS != nil,
		HostKey: func() (backup.HostKey, error) {
			backend.wait(1500 * time.Millisecond)
			return backup.HostKey{Address: "backup.example.com:22", Fingerprint: "SHA256:Qm3xW9Zl1pYc0dJ4kq7Vn2bHf8sT5rUe6gAiLoXyN0w"}, nil
		},
		Log: os.Stderr,
	})
	if err != nil {
		return err
	}
	if err := server.PreviewHistory(backend.sampleAt); err != nil {
		return err
	}
	server.PreviewHostname("web-1")
	if err := server.PreviewSignIn("admin", "preview-password"); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Abr panel preview with made-up data, signed in as admin\n")
	for _, url := range urls(listener.Addr().(*net.TCPAddr)) {
		fmt.Fprintf(os.Stderr, "  %s\n", url)
	}
	fmt.Fprintf(os.Stderr, "State: %s\n", dir)
	if webFS != nil {
		fmt.Fprintf(os.Stderr, "Templates and CSS are read from %s: keep scripts/panel-css.sh --watch running and refresh.\n", *web)
	}
	fmt.Fprintln(os.Stderr, "Restart after changing Go code; Ctrl-C stops.")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return server.Serve(ctx, listener)
}

// urls lists where the preview can be opened, including this computer's
// network addresses when it listens on all of them.
func urls(addr *net.TCPAddr) []string {
	port := strconv.Itoa(addr.Port)
	if !addr.IP.IsUnspecified() {
		return []string{"http://" + net.JoinHostPort(addr.IP.String(), port)}
	}
	result := []string{"http://localhost:" + port}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			result = append(result, "http://"+net.JoinHostPort(n.IP.String(), port))
		}
	}
	return result
}
