package tui

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"abr/internal/config"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
)

func finishStep(t *testing.T, m *model) {
	t.Helper()
	for !receive(t, m).done {
	}
}

func approve(m *model) {
	press(m, 'y')
	press(m, tea.KeyEnter)
}

func TestSetupWorkflowRunsGitAndComposerThenShowsTablePlus(t *testing.T) {
	o := testOptions(t)
	var commands []string
	o.RunCommand = func(args []string, out io.Writer) error {
		commands = append(commands, strings.Join(args, " "))
		if args[0] == "git" {
			_, _ = io.WriteString(out, "ssh-ed25519 fixture-public-key my-vps\n")
		}
		if args[0] == "database" {
			_, _ = io.WriteString(out, "TablePlus login\nDatabase password: fixture-db-password\n")
		}
		return nil
	}
	o.ComposerAuth = func(repository, username, password string, _ io.Writer) error {
		if repository != "nova.laravel.com" || username != "fixture@example.invalid" || password != "fixture-private-token" {
			return errors.New("incorrect Composer credentials")
		}
		commands = append(commands, "composer credentials")
		return nil
	}
	m := newModel(o)
	m.setupForm()
	m.Update(tea.PasteMsg{Content: "my-vps"})
	m.next()
	approve(m)
	finishStep(t, m)
	if len(commands) != 2 || !strings.HasPrefix(commands[0], "setup --hostname my-vps") || commands[1] != "git setup" || !strings.Contains(m.output, "fixture-public-key") || !strings.Contains(viewText(m), "Enter continue") {
		t.Fatal("setup did not automatically create/display its GitHub key", commands)
	}
	press(m, tea.KeyEnter)
	if !strings.Contains(viewText(m), "Composer credentials") {
		t.Fatal("setup returned to a menu")
	}
	m.next()
	m.form.NextGroup()
	m.Update(tea.PasteMsg{Content: "fixture@example.invalid"})
	m.form.NextGroup()
	m.Update(tea.PasteMsg{Content: "fixture-private-token"})
	m.next()
	if !m.busy || m.page != "output" {
		t.Fatal("setup asked for a second credential review")
	}
	finishStep(t, m) // Composer → TablePlus command.
	finishStep(t, m)
	if !slices.Equal(commands[2:], []string{"composer credentials", "database --admin --show"}) || !strings.Contains(m.output, "fixture-db-password") || strings.Contains(m.output, "fixture-private-token") {
		t.Fatal("setup did not end with TablePlus credentials", commands)
	}
	press(m, tea.KeyEscape)
	if m.output != "" {
		t.Fatal("setup credentials retained after leaving")
	}
}

func TestSetupCanSkipComposerAndStopsBeforeGitOnFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		o := testOptions(t)
		var commands []string
		o.RunCommand = func(args []string, _ io.Writer) error {
			commands = append(commands, strings.Join(args, " "))
			if fail {
				return errors.New("setup failed")
			}
			return nil
		}
		m := newModel(o)
		m.setupForm()
		m.next()
		approve(m)
		finishStep(t, m)
		if fail {
			press(m, tea.KeyEnter)
			if len(commands) != 1 || m.page != "home" {
				t.Fatal("failed setup continued")
			}
			continue
		}
		press(m, tea.KeyEnter)
		press(m, tea.KeyDown)
		m.next()
		finishStep(t, m)
		if len(commands) != 3 || commands[2] != "database --admin --show" {
			t.Fatal("skipping Composer did not finish setup")
		}
	}
}

func TestCloneWorkflowCarriesDetectedFrameworkAndNameThroughDeployment(t *testing.T) {
	for _, kind := range []string{"laravel", "nuxt"} {
		t.Run(kind, func(t *testing.T) {
			o := testOptions(t)
			var commands []string
			o.RunCommand = func(args []string, out io.Writer) error {
				commands = append(commands, strings.Join(args, " "))
				if args[0] == "clone" {
					dir := filepath.Join(o.AppsDir, args[2])
					if err := os.MkdirAll(dir, 0755); err != nil {
						return err
					}
					file := "artisan"
					if kind == "nuxt" {
						file = "nuxt.config.ts"
					}
					if err := os.WriteFile(filepath.Join(dir, file), []byte(""), 0600); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(dir, ".env.example"), []byte(""), 0600)
				}
				if args[0] == "env" {
					_, _ = io.WriteString(out, "Prepared .env; set managed MySQL values\n")
				}
				return nil
			}
			m := newModel(o)
			m.cloneForm()
			m.Update(tea.PasteMsg{Content: "git@github.com:owner/app.git"})
			m.form.NextGroup()
			m.Update(tea.PasteMsg{Content: "example-app"})
			m.next()
			approve(m)
			finishStep(t, m)
			if view := viewText(m); !strings.Contains(view, "Primary domain") || strings.Contains(view, "Application type") || strings.Contains(view, "Application name") || !strings.Contains(m.notice, "Detected "+kind) {
				t.Fatalf("clone did not directly open domain field: %s", view)
			}
			m.Update(tea.PasteMsg{Content: "example.com"})
			m.next()
			args := strings.Join(m.current.args, " ")
			if !strings.Contains(args, "--name example-app --type "+kind+" --domain example.com --canonical-host www") {
				t.Fatal("lost detected registration values", args)
			}
			if kind == "nuxt" && strings.Contains(args, "--web-driver") {
				t.Fatal("Nuxt asked for Laravel settings")
			}
			approve(m)
			finishStep(t, m) // Register → env.
			finishStep(t, m)
			if m.busy || !strings.Contains(m.output, "Prepared .env") || commands[len(commands)-1] != "env example-app" {
				t.Fatal("did not prepare environment")
			}
			press(m, tea.KeyEnter)
			press(m, tea.KeyDown) // Skip editor.
			m.next()
			finishStep(t, m)
			if commands[len(commands)-1] != "deploy example-app --no-pull" || m.result != nil {
				t.Fatal("did not deploy the cloned checkout", commands)
			}
		})
	}
}

func TestUnknownFrameworkKeepsNameAndAsksOnlyForType(t *testing.T) {
	o := testOptions(t)
	if err := os.MkdirAll(filepath.Join(o.AppsDir, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	m := newModel(o)
	m.clonedRegistration("app")
	if !strings.Contains(viewText(m), "Application type") {
		t.Fatal("unknown framework silently assumed")
	}
	m.form.NextGroup()
	if !strings.Contains(viewText(m), "Primary domain") {
		t.Fatal("unknown framework asked for name again")
	}
	m.next()
	if !strings.Contains(strings.Join(m.current.args, " "), "--name app") {
		t.Fatal("unknown framework lost clone name")
	}
}

func TestCloneWithoutEnvExampleDeploysDirectlyForBothFrameworks(t *testing.T) {
	for _, kind := range []string{"laravel", "nuxt"} {
		t.Run(kind, func(t *testing.T) {
			o := testOptions(t)
			var commands []string
			o.RunCommand = func(args []string, out io.Writer) error {
				commands = append(commands, strings.Join(args, " "))
				if args[0] == "clone" {
					dir := filepath.Join(o.AppsDir, args[2])
					if err := os.MkdirAll(dir, 0755); err != nil {
						return err
					}
					file := "artisan"
					if kind == "nuxt" {
						file = "nuxt.config.ts"
					}
					return os.WriteFile(filepath.Join(dir, file), nil, 0600)
				}
				if args[0] == "env" || args[0] == "database" {
					t.Error("unexpected environment or database command")
				}
				return nil
			}
			o.EnvEditor = func(string) (*exec.Cmd, func() (bool, error), error) {
				t.Error("missing example opened an editor")
				return nil, nil, errors.New("unexpected editor")
			}
			m := newModel(o)
			m.cloneForm()
			m.Update(tea.PasteMsg{Content: "git@github.com:owner/app.git"})
			m.form.NextGroup()
			m.Update(tea.PasteMsg{Content: "example-app"})
			m.next()
			approve(m)
			finishStep(t, m)
			m.Update(tea.PasteMsg{Content: "example.com"})
			m.next()
			if kind == "nuxt" {
				for _, unsupported := range []string{"database", "PHP", "Octane", "queue", "scheduler", "Nightwatch", "Inertia", "Composer", "migrations"} {
					if strings.Contains(m.reviewText, unsupported) || strings.Contains(strings.Join(m.current.args, " "), "--"+unsupported) {
						t.Fatalf("Nuxt registration includes %s", unsupported)
					}
				}
			}
			approve(m)
			finishStep(t, m) // Register → deploy, with no environment step.
			if !m.busy || !strings.Contains(m.output, "skipped environment") || strings.Join(m.current.args, " ") != "deploy example-app --no-pull" {
				t.Fatal("missing example did not go directly to deployment")
			}
			finishStep(t, m)
			if m.result != nil || len(commands) != 3 || commands[0] != "clone git@github.com:owner/app.git example-app" || !strings.Contains(commands[1], "--type "+kind) || commands[2] != "deploy example-app --no-pull" {
				t.Fatalf("unexpected clone workflow: %v", commands)
			}
		})
	}
}

func TestDetectedNuxtFormOmitsEveryLaravelFieldIncludingAdvancedFields(t *testing.T) {
	m := newModel(testOptions(t))
	m.registrationForm("frontend", "nuxt", true)
	for step := 0; m.form.State == huh.StateNormal; step++ {
		if step > 15 {
			t.Fatal("Nuxt form cannot advance")
		}
		view := viewText(m)
		for _, unsupported := range []string{"PHP-FPM", "Octane", "Queue workers", "MySQL", "Scheduler", "Nightwatch", "Inertia SSR", "Laravel"} {
			if strings.Contains(view, unsupported) {
				t.Fatalf("Nuxt form includes %s: %s", unsupported, view)
			}
		}
		if strings.Contains(view, "Advanced settings?") {
			press(m, tea.KeyDown) // Exercise advanced fields too.
		}
		m.form.NextGroup()
	}
}

func TestWorkflowFailuresAndPreviewsDoNotAdvance(t *testing.T) {
	for _, stage := range []string{"clone", "register", "env"} {
		for _, preview := range []bool{false, true} {
			t.Run(stage+"/"+map[bool]string{false: "failure", true: "preview"}[preview], func(t *testing.T) {
				o := testOptions(t)
				o.DryRun = preview
				o.RunCommand = func([]string, io.Writer) error {
					if !preview {
						return errors.New("step failed")
					}
					return nil
				}
				m := newModel(o)
				advanced := false
				m.start(action{title: stage, args: []string{stage, "app"}, after: func() tea.Cmd { advanced = true; return nil }, continueWith: func() tea.Cmd { advanced = true; return nil }})
				finishStep(t, m)
				press(m, tea.KeyEnter)
				if advanced || m.page != "home" {
					t.Fatal("failure or preview advanced workflow")
				}
			})
		}
	}
}

func TestEnvironmentEditorSuccessDeploysAndFailureStops(t *testing.T) {
	o := testOptions(t)
	dir := filepath.Join(o.AppsDir, "app")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env.example"), []byte(""), 0600); err != nil {
		t.Fatal(err)
	}
	var command string
	o.RunCommand = func(args []string, _ io.Writer) error { command = strings.Join(args, " "); return nil }
	o.EnvEditor = func(name string) (*exec.Cmd, func() (bool, error), error) {
		if name != "app" {
			t.Fatal("wrong editor app")
		}
		return exec.Command("true"), func() (bool, error) { return false, nil }, nil
	}
	m := newModel(o)
	m.environmentChoice("app")
	cmd := m.next()
	if cmd == nil || !m.busy || command != "" {
		t.Fatal("editor did not suspend deployment")
	}
	m.Update(editorFinished{name: "app", initial: true})
	finishStep(t, m)
	if command != "deploy app --no-pull" {
		t.Fatal("editor completion did not start deployment")
	}
	command = ""
	m.Update(editorFinished{name: "app", err: errors.New("editor failed")})
	if command != "" || m.busy || m.result == nil {
		t.Fatal("failed editor started deployment")
	}
}

func TestAppEnvironmentEditorDeploysOnlyChangedContents(t *testing.T) {
	for _, kind := range []string{"laravel", "nuxt"} {
		for _, outcome := range []string{"changed", "unchanged", "editor-error", "check-error", "deploy-error"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				o := testOptions(t)
				a := navigationApp("example")
				if kind == "nuxt" {
					a.Type, a.Web, a.Database = kind, config.Web{}, config.Database{}
				}
				saveApps(t, o, a)
				var commands []string
				o.RunCommand = func(args []string, _ io.Writer) error {
					commands = append(commands, strings.Join(args, " "))
					if outcome == "deploy-error" {
						return errors.New("deployment failed")
					}
					return nil
				}
				checks := 0
				changed := func() (bool, error) {
					checks++
					if outcome == "check-error" {
						return false, errors.New("cannot read .env")
					}
					return outcome != "unchanged", nil
				}
				editorCalls := 0
				o.EnvEditor = func(name string) (*exec.Cmd, func() (bool, error), error) {
					editorCalls++
					if name != a.Name {
						t.Fatal("wrong editor app")
					}
					return exec.Command("true"), changed, nil
				}
				m := newModel(o)
				m.width, m.height = 100, 40
				m.appMenu(a)
				if !strings.Contains(viewText(m), "Edit .env") {
					t.Fatal("app environment action missing")
				}
				for range 6 {
					press(m, tea.KeyDown)
				}
				if cmd := m.next(); cmd == nil || editorCalls != 1 || !m.busy || len(commands) != 0 {
					t.Fatal("app menu did not open editor before deployment")
				}
				var editorErr error
				if outcome == "editor-error" {
					editorErr = errors.New("editor failed")
				}
				m.Update(editorFinished{name: a.Name, changed: changed, err: editorErr})
				if outcome == "changed" || outcome == "deploy-error" {
					finishStep(t, m)
					if !slices.Equal(commands, []string{"deploy example --no-pull"}) {
						t.Fatalf("did not deploy current checkout exactly once: %v", commands)
					}
					if (m.result != nil) != (outcome == "deploy-error") {
						t.Fatal("deployment result was not reported")
					}
				} else if len(commands) != 0 || m.busy {
					t.Fatal("unchanged or failed edit started deployment")
				}
				if outcome == "unchanged" && (m.title != a.Name || !strings.Contains(m.notice, "deployment skipped") || m.result != nil) {
					t.Fatal("unchanged edit did not return to app menu with explanation")
				}
				if (outcome == "editor-error" || outcome == "check-error") && m.result == nil {
					t.Fatal("edit/check error was not reported")
				}
				wantChecks := 1
				if outcome == "editor-error" {
					wantChecks = 0
				}
				if checks != wantChecks {
					t.Fatalf("change checks = %d, want %d", checks, wantChecks)
				}
			})
		}
	}
}

func TestAppEnvironmentEditorUnavailableStopsWorkflow(t *testing.T) {
	for _, outcome := range []string{"preview", "unavailable", "missing-env", "missing-process", "missing-check"} {
		t.Run(outcome, func(t *testing.T) {
			o := testOptions(t)
			o.DryRun = outcome == "preview"
			o.RunCommand = func([]string, io.Writer) error {
				t.Error("unavailable editor started deployment")
				return nil
			}
			if outcome != "unavailable" {
				o.EnvEditor = func(string) (*exec.Cmd, func() (bool, error), error) {
					if outcome == "preview" {
						t.Error("preview opened editor")
					}
					if outcome == "missing-env" {
						return nil, nil, os.ErrNotExist
					}
					if outcome == "missing-process" {
						return nil, func() (bool, error) { return false, nil }, nil
					}
					return exec.Command("true"), nil, nil
				}
			}
			m := newModel(o)
			if cmd := m.appAction(navigationApp("example"), "edit-env"); cmd != nil || m.busy || m.result == nil {
				t.Fatal("unavailable editor did not stop with an error")
			}
		})
	}
}

func TestRollbackChoosesAKeptRelease(t *testing.T) {
	o := testOptions(t)
	o.ReleaseChoices = func(name string) (string, []string, error) {
		return "20261208T100000Z-bbbbbbbbbbbb", []string{"20261207T100000Z-aaaaaaaaaaaa"}, nil
	}
	m := newModel(o)
	m.width, m.height = 100, 40
	m.rollbackForm(config.App{Name: "example", Type: "laravel"})
	if !strings.Contains(viewText(m), "commit aaaaaaaaaaaa") {
		t.Fatal("kept release not offered")
	}
	m.next()
	if got := strings.Join(m.current.args, " "); got != "rollback example --release 20261207T100000Z-aaaaaaaaaaaa" || m.approved {
		t.Fatalf("rollback not reviewed before running: %q", got)
	}
	o.ReleaseChoices = func(string) (string, []string, error) { return "", nil, nil }
	m = newModel(o)
	m.rollbackForm(config.App{Name: "example", Type: "laravel"})
	if !strings.Contains(m.notice, "no releases yet") {
		t.Fatal("app without releases offered a rollback")
	}
}
