package fastcgi

import (
	"net"
	"net/http"
	"net/http/fcgi"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDoSendsParametersAndReadsOutput(t *testing.T) {
	// Socket paths are limited to about 100 bytes; macOS temporary paths are long.
	dir, err := os.MkdirTemp("/tmp", "fcgi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "fpm.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	long := strings.Repeat("x", 300)
	go fcgi.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env := fcgi.ProcessEnv(r)
		w.Write([]byte(env["SCRIPT_FILENAME"] + "|" + env["ABR_LONG"]))
	}))
	response, err := Do("unix", socket, map[string]string{"SCRIPT_FILENAME": "/run/abr/script.php", "REQUEST_METHOD": "GET", "SERVER_PROTOCOL": "HTTP/1.1", "ABR_LONG": long}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(response.Stdout), "/run/abr/script.php|"+long) || response.ExitStatus != 0 {
		t.Fatalf("%q %d", response.Stdout, response.ExitStatus)
	}
}

func TestDoFailsWithoutServer(t *testing.T) {
	if _, err := Do("unix", filepath.Join(t.TempDir(), "missing.sock"), nil, time.Second); err == nil {
		t.Fatal("missing server accepted")
	}
}
