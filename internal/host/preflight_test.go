package host

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"abr/internal/services"
)

func TestNuxtRegistrationAndPreflightNeedOnlyFrontendDependencies(t *testing.T) {
	h, runner, _, a := fixture(t)
	a.Type, a.Web.Driver = "nuxt", ""
	for _, name := range []string{".env", "artisan", "composer.json", "composer.lock"} {
		if err := os.Remove(filepath.Join(a.Directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.preflight(a, nil, strings.Repeat("a", 40), true); err != nil {
		t.Fatal(err)
	}
	node, npm := false, false
	for _, command := range runner.calls {
		if command.Name == "mysql" || strings.Contains(command.Name, "php") || slices.Contains(command.Args, "composer") || slices.Contains(command.Args, "artisan") {
			t.Fatalf("Nuxt ran Laravel host work: %s %v", command.Name, command.Args)
		}
		node = node || slices.Contains(command.Args, "node")
		npm = npm || slices.Contains(command.Args, "npm")
	}
	if !node || !npm {
		t.Fatal("Nuxt did not check frontend dependencies")
	}
	if _, err := os.Stat(h.path(h.credentialsPath(a.Name))); !os.IsNotExist(err) {
		t.Fatal("Nuxt registration created database credentials")
	}
}

func TestPreflightFailuresLeaveRunningAppAndCheckoutUntouched(t *testing.T) {
	for _, failure := range []string{"env", "composer-lock", "package-lock", "platform", "composer-auth", "npm", "fetch", "diverged", "incoming-lock", "incoming-platform"} {
		t.Run(failure, func(t *testing.T) {
			h, runner, out, a := fixture(t)
			if _, err := h.Register(a, nil); err != nil {
				t.Fatal(err)
			}
			path := "/etc/caddy/abr.d/abr-app.caddy"
			contents := []byte(services.Marker + "\nlive app\n")
			if err := h.write(path, contents, 0644); err != nil {
				t.Fatal(err)
			}
			if err := h.saveManifest(manifest{Version: 1, App: a.Name, User: a.User, Files: []string{path}, Units: []string{"abr-app-queue@1.service"}, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			noPull := true
			switch failure {
			case "env":
				os.Remove(filepath.Join(a.Directory, ".env"))
			case "composer-lock":
				os.Remove(filepath.Join(a.Directory, "composer.lock"))
			case "package-lock":
				os.Remove(filepath.Join(a.Directory, "package-lock.json"))
			case "fetch", "diverged", "incoming-lock", "incoming-platform":
				noPull = false
			}
			runner.calls = nil
			runner.fail = func(cmd Command) error {
				args := strings.Join(cmd.Args, " ")
				if cmd.Name != "runuser" {
					return nil
				}
				if (failure == "platform" || failure == "incoming-platform") && strings.Contains(args, "check-platform-reqs --lock") {
					return testExit(2)
				}
				if failure == "composer-auth" && slices.Contains(cmd.Args, "--download-only") {
					fmt.Fprintln(cmd.Stderr, "  The \"https://repo.example.com/a.zip?token=fixture-token\" file could not be downloaded (HTTP/2 404 )")
					return testExit(100)
				}
				if failure == "npm" && strings.Contains(args, "npm ci --ignore-scripts") {
					return testExit(1)
				}
				if failure == "fetch" && slices.Contains(cmd.Args, "fetch") {
					return testExit(128)
				}
				if failure == "diverged" && slices.Contains(cmd.Args, "merge-base") {
					return testExit(1)
				}
				if failure == "incoming-lock" && slices.Contains(cmd.Args, "cat-file") && strings.HasSuffix(cmd.Args[len(cmd.Args)-1], ":composer.lock") {
					return testExit(128)
				}
				return nil
			}
			err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: noPull})
			if err == nil {
				t.Fatal("failed preflight reported success")
			}
			if failure == "composer-auth" && (!strings.Contains(err.Error(), "abr composer auth") || !strings.Contains(err.Error(), `"repo.example.com" file could not be downloaded (HTTP/2 404 )`) || strings.Contains(err.Error(), "fixture-token") || strings.Contains(out.String(), "retrying")) {
				t.Fatalf("refused download was retried, leaked its URL or lost its guidance: %v", err)
			}
			for _, cmd := range runner.calls {
				if cmd.Name == "systemctl" || cmd.Name == "caddy" || (cmd.Name == "runuser" && slices.Contains(cmd.Args, "merge")) {
					t.Fatalf("preflight modified running app: %s %v", cmd.Name, cmd.Args)
				}
			}
			got, err := h.read(path)
			if err != nil || !bytes.Equal(contents, got) {
				t.Fatal("live routing changed")
			}
			manifest, _, err := h.loadManifest(a)
			if err != nil || !manifest.Enabled {
				t.Fatal("app disabled")
			}
			stages, _ := filepath.Glob(filepath.Join(h.AppsDir, ".abr-preflight-*"))
			if len(stages) != 0 {
				t.Fatal("preflight directory leaked")
			}
			if strings.Contains(out.String(), "Deployed app") {
				t.Fatal("false success")
			}
		})
	}
}

func TestPreflightChecksFetchedFilesAndReleasesOnlyCheckedCommit(t *testing.T) {
	h, runner, _, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("b", 40)
	merged := false
	h.Runner = transferRunner{func(cmd Command) ([]byte, error) {
		if cmd.Name == "runuser" && slices.Contains(cmd.Args, "rev-parse") {
			return []byte(sha), nil
		}
		if cmd.Name == "runuser" && slices.Contains(cmd.Args, "show") && strings.HasSuffix(cmd.Args[len(cmd.Args)-1], ":package.json") {
			return []byte(`{"name":"incoming"}`), nil
		}
		if cmd.Name == "runuser" && slices.Contains(cmd.Args, "npm") && slices.Contains(cmd.Args, "ci") && slices.Contains(cmd.Args, "--ignore-scripts") {
			data, err := os.ReadFile(filepath.Join(cmd.Dir, "package.json"))
			if err != nil || !bytes.Contains(data, []byte("incoming")) || cmd.Dir == a.Directory || cmd.Private || !slices.Contains(cmd.Args, "--engine-strict") {
				t.Fatal("preflight did not isolate fetched dependencies")
			}
		}
		if cmd.Name == "runuser" && slices.Contains(cmd.Args, "worktree") {
			merged = true
			if cmd.Args[len(cmd.Args)-1] != sha {
				t.Fatal("released a different commit")
			}
			return nil, fmt.Errorf("stop after checking out the checked commit")
		}
		return runner.Run(cmd)
	}}
	if err := h.Deploy([]string{a.Name}, DeployOptions{}); err == nil || !merged {
		t.Fatalf("did not reach the release checkout: %v", err)
	}
}

func TestComposerDownloadRetriesInterruptedConnections(t *testing.T) {
	h, runner, out, a := fixture(t)
	delay := fetchRetryDelay
	fetchRetryDelay = 0
	t.Cleanup(func() { fetchRetryDelay = delay })
	downloads, failures, code := 0, 2, 100
	runner.fail = func(c Command) error {
		if slices.Contains(c.Args, "--download-only") {
			downloads++
			if downloads <= failures {
				fmt.Fprint(c.Stderr, "    Failed to download a/b from dist: curl error 28\n\nIn CurlDownloader.php line 580:\n\n  curl error 28 while downloading https://user:fixture-token@codeload.github.com/a/b: Operation timed out  \n\ninstall [--prefer-dist]\n")
				return testExit(code)
			}
		}
		return nil
	}
	if err := h.downloadComposerPackages(a, nil); err != nil || downloads != 3 {
		t.Fatalf("download was not retried: %v after %d attempts", err, downloads)
	}
	reason := "curl error 28 while downloading codeload.github.com: Operation timed out"
	if !strings.Contains(out.String(), "failed ("+reason+"); retrying (3 of 3)") {
		t.Fatalf("retry and its reason not reported:\n%s", out)
	}
	downloads, failures = 0, 10
	err := h.downloadComposerPackages(a, nil)
	if err == nil || downloads != fetchAttempts || !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "composer auth") || strings.Contains(err.Error(), "fixture-token") {
		t.Fatalf("download retried without bound or reported the wrong cause: %v after %d attempts", err, downloads)
	}
	downloads, code = 0, 2
	if err := h.downloadComposerPackages(a, nil); err == nil || downloads != 1 {
		t.Fatalf("failure other than a download was retried: %v after %d attempts", err, downloads)
	}
}

func TestExecRunnerLogsCapturedErrorsUnlessPrivate(t *testing.T) {
	for _, private := range []bool{false, true} {
		var log, captured bytes.Buffer
		_, err := (ExecRunner{Output: &log}).Run(Command{Name: "sh", Args: []string{"-c", "echo reason >&2"}, Stream: true, Private: private, Stderr: &captured})
		if err != nil || captured.String() != "reason\n" || (log.Len() == 0) != private {
			t.Fatalf("private=%v: captured %q, logged %q, %v", private, captured.String(), log.String(), err)
		}
	}
}

func TestComposerDownloadExplainsRefusedSignedLinks(t *testing.T) {
	h, runner, out, a := fixture(t)
	runner.fail = func(c Command) error {
		if slices.Contains(c.Args, "--download-only") {
			fmt.Fprintln(c.Stderr, "  The 'https://storage.example.com/nova.zip?X-Amz-Credential=fixture-token&X-Amz-Signature=fixture-token' URL could not be accessed (HTTP 403): HTTP/1.1 403 Forbidden  ")
			return testExit(100)
		}
		return nil
	}
	err := h.downloadComposerPackages(a, nil)
	if err == nil || !strings.Contains(err.Error(), "The 'storage.example.com' URL could not be accessed (HTTP 403)") || !strings.Contains(err.Error(), "saved credentials are not the cause") || strings.Contains(err.Error(), "abr composer auth") || strings.Contains(err.Error()+out.String(), "fixture-token") || strings.Contains(out.String(), "retrying") {
		t.Fatalf("refused signed link was misreported: %v\n%s", err, out)
	}
}

func TestComposerDownloadFallsBackToProxy(t *testing.T) {
	h, runner, out, a := fixture(t)
	delay := fetchRetryDelay
	fetchRetryDelay = 0
	t.Cleanup(func() { fetchRetryDelay = delay })
	const proxy = "socks5h://127.0.0.1:1080"
	if err := h.ComposerProxy(proxy); err != nil {
		t.Fatal(err)
	}
	var used []bool
	directFails, proxyFails := true, false
	runner.fail = func(c Command) error {
		if !slices.Contains(c.Args, "--download-only") {
			return nil
		}
		viaProxy := slices.Contains(c.Args, "https_proxy="+proxy)
		used = append(used, viaProxy)
		if (viaProxy && proxyFails) || (!viaProxy && directFails) {
			fmt.Fprintln(c.Stderr, "  The 'https://storage.example.com/nova.zip?X-Amz-Signature=x' URL could not be accessed (HTTP 403): HTTP/1.1 403 Forbidden")
			return testExit(100)
		}
		return nil
	}
	if err := h.downloadComposerPackages(a, nil); err != nil || !slices.Equal(used, []bool{false, true}) || !strings.Contains(out.String(), "retrying through the proxy") {
		t.Fatalf("refused download did not fall back to the proxy: %v %v\n%s", err, used, out)
	}
	used, proxyFails = nil, true
	if err := h.downloadComposerPackages(a, nil); err == nil || !slices.Equal(used, []bool{false, true}) || !strings.Contains(err.Error(), "directly and through the proxy") {
		t.Fatalf("download refused through the proxy was misreported: %v %v", err, used)
	}
	used, directFails = nil, false
	if err := h.downloadComposerPackages(a, nil); err != nil || !slices.Equal(used, []bool{false}) {
		t.Fatalf("working direct download used the proxy: %v %v", err, used)
	}
	used, directFails = nil, true
	if err := h.ComposerProxy(""); err != nil {
		t.Fatal(err)
	}
	if err := h.downloadComposerPackages(a, nil); err == nil || !slices.Equal(used, []bool{false}) || !strings.Contains(err.Error(), "abr composer proxy URL") {
		t.Fatalf("removed proxy was used or not suggested: %v %v", err, used)
	}
}

func TestComposerProxyRejectsUnusableURLs(t *testing.T) {
	h, _, _, _ := fixture(t)
	for _, proxy := range []string{"127.0.0.1:1080", "socks5h://127.0.0.1", "ftp://127.0.0.1:21", "socks5h://user:fixture-token@127.0.0.1:1080", "http://127.0.0.1:8080/path", "http://127.0.0.1:8080?x=1"} {
		if err := h.ComposerProxy(proxy); err == nil || strings.Contains(err.Error(), "fixture-token") {
			t.Fatalf("accepted or exposed %q: %v", proxy, err)
		}
	}
	if _, err := os.Stat(h.path(h.composerProxyPath())); !os.IsNotExist(err) {
		t.Fatal("rejected proxy was saved")
	}
}
