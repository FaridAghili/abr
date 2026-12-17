// Package tui presents the existing CLI operations without implementing host logic.
package tui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"abr/internal/backup"
	"abr/internal/config"
	"abr/internal/laravellog"
	"abr/internal/release"
	"abr/internal/resources"
	"abr/internal/table"
)

// Options supplies paths and a command runner shared with the noninteractive CLI.
// RunCommand must not write to the terminal directly or launch another TUI.
type Options struct {
	Version, ConfigPath, StateDir, TemplatesDir, AppsDir string
	RoadRunnerVersion                                    string
	DryRun                                               bool
	Input                                                io.Reader
	Output                                               io.Writer
	RunCommand                                           func([]string, io.Writer) error
	ComposerAuth                                         func(string, string, string, io.Writer) error
	BackupConfigure                                      func(backup.Destination, string, io.Writer) error
	BackupHostKey                                        func(io.Writer) (backup.HostKey, error)
	BackupTrust                                          func(string, io.Writer) error
	EnvEditor                                            func(string) (*exec.Cmd, func() (bool, error), error)
	// ArtisanShell also returns what to run once the shell ends.
	ArtisanShell func(string) (*exec.Cmd, func(), error)
	// ReleaseChoices returns an app's serving release and the others, newest first.
	ReleaseChoices func(string) (string, []string, error)
	// LaravelErrors groups a Laravel app's recent log errors, newest first.
	LaravelErrors func(string) ([]laravellog.Group, error)
	// Usage measures since previous, or over a short window when it is nil.
	Usage func(string, *resources.Sample) (resources.Report, resources.Sample, error)
}

func Run(o Options) error {
	if o.RunCommand == nil {
		return errors.New("TUI requires a command runner")
	}
	_, err := tea.NewProgram(newModel(o), tea.WithInput(o.Input), tea.WithOutput(o.Output)).Run()
	return err
}

type action struct {
	title        string
	args         []string
	note         string
	run          func(io.Writer) error // Credential operations never put tokens in args.
	after        func() tea.Cmd        // Continue immediately after successful execution.
	continueWith func() tea.Cmd        // Keep output visible until Enter continues the workflow.
}
type event struct {
	text  string
	table *table.Table
	err   error
	done  bool
}
type streamWriter struct{ events chan event }

func (w streamWriter) Write(p []byte) (int, error) {
	// Bound individual messages even when a subprocess makes one enormous write.
	for start := 0; start < len(p); {
		end := min(start+4096, len(p))
		for end < len(p) && !utf8.RuneStart(p[end]) && end > start {
			end--
		}
		if end == start {
			end = min(start+4096, len(p))
		}
		w.events <- event{text: string(p[start:end])}
		start = end
	}
	return len(p), nil
}

// WriteTable lets commands hand over tables to be drawn in the TUI palette.
func (w streamWriter) WriteTable(t table.Table) error {
	w.events <- event{table: &t}
	return nil
}
func waitEvent(ch <-chan event) tea.Cmd { return func() tea.Msg { return <-ch } }

const outputLimit = 128 * 1024

type model struct {
	options              Options
	dark                 bool
	width, height        int
	form                 *huh.Form
	groups               []*huh.Group
	next                 func() tea.Cmd
	back, menu           func() tea.Cmd
	page, title, context string
	current              action
	busy                 bool
	result               error
	output               string
	lineLength           int
	events               chan event
	viewport             viewport.Model
	spinner              spinner.Model
	notice               string
	approved             bool
	reviewText           string
	stats                *statsView
	generation           int // Drops measurements from a monitor that was left.
	rows, nextRows       map[string][]tableCell
	choices              map[string]string // Last option opened in each menu, by title.
}

func newModel(o Options) *model {
	m := &model{options: o, dark: true, width: 80, height: 24, viewport: viewport.New(viewport.WithWidth(76), viewport.WithHeight(14)), spinner: spinner.New(spinner.WithSpinner(spinner.Dot), spinner.WithStyle(colors(true).accent))}
	m.viewport.SoftWrap = true
	m.home()
	return m
}
func (m *model) Init() tea.Cmd { return tea.Batch(m.form.Init(), tea.RequestBackgroundColor) }
func (m *model) setForm(page, title string, next func() tea.Cmd, groups ...*huh.Group) tea.Cmd {
	if page == "form" {
		m.back = m.menu
	}
	m.page, m.title, m.next = page, title, next
	m.groups = groups
	m.rows, m.nextRows = m.nextRows, nil
	m.form = huh.NewForm(groups...).WithTheme(huh.ThemeFunc(func(bool) *huh.Styles { return formTheme(m.dark) })).WithKeyMap(listKeyMap()).WithShowHelp(false)
	return tea.Batch(m.resizeForm(), m.form.Init())
}

// remember keeps a menu's opened option, so returning to the menu starts there.
func (m *model) remember() {
	switch m.page {
	case "home", "menu", "apps", "app":
	default:
		return
	}
	if field, ok := m.form.GetFocusedField().(*huh.Select[string]); ok {
		if value, _ := field.GetValue().(string); value != "back" {
			if m.choices == nil {
				m.choices = map[string]string{}
			}
			m.choices[m.title] = value
		}
	}
}

// choice is the option to start a menu on: the one last opened there.
func (m *model) choice(title string) string { return m.choices[title] }

func (m *model) bodyWidth() int { return max(20, min(m.width-4, 96)) }
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, ansi.Strip(s))
}
func (m *model) home() tea.Cmd {
	m.menu, m.back = m.home, nil
	// No state mutation on opening the dashboard, and no inferred service health.
	m.output, m.result, m.notice, m.context = "", nil, "", ""
	m.lineLength = 0
	m.current = action{}
	m.reviewText = ""
	m.viewport.SetContent("")
	m.events = nil
	m.next = nil
	c, err := config.Load(m.options.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.notice = "No configuration yet. Set up the VPS or register your first application."
		} else {
			m.notice = clean(err.Error())
		}
	}
	selected := m.choice("Main menu")
	return m.setForm("home", "Main menu", func() tea.Cmd {
		switch selected {
		case "apps":
			return m.appsMenu()
		case "groups":
			return m.groupsMenu()
		case "add":
			return m.addMenu()
		case "monitor":
			return m.statsMonitor("")
		case "server":
			return m.serverMenu()
		case "tools":
			return m.toolsMenu()
		case "quit":
			return tea.Quit
		}
		return m.home()
	}, huh.NewGroup(huh.NewSelect[string]().Title("Choose a section").Description("Manage apps, watch their load, or maintain the server.").Options(
		huh.NewOption(fmt.Sprintf("Apps (%d)", len(c.Apps)), "apps"),
		huh.NewOption(fmt.Sprintf("Groups (%d) · deploy related apps in order", len(c.Groups)), "groups"),
		huh.NewOption("Add application", "add"),
		huh.NewOption("Resource monitor · live CPU & memory", "monitor"),
		huh.NewOption("Server & credentials", "server"),
		huh.NewOption("Tools", "tools"),
		huh.NewOption("Quit", "quit")).Value(&selected)))
}

func (m *model) addMenu() tea.Cmd {
	m.menu, m.back = m.addMenu, m.home
	m.notice, m.context = "", ""
	selected := m.choice("Add application")
	return m.setForm("menu", "Add application", func() tea.Cmd {
		switch selected {
		case "clone":
			return m.cloneForm()
		case "register":
			return m.registerForm()
		}
		return m.home()
	}, huh.NewGroup(huh.NewSelect[string]().Title("How is the project added?").Description("Clone continues into registration, .env and the first deployment.\nExample: Register application for a project already in /srv/apps/NAME.").Options(
		huh.NewOption("Clone application", "clone"),
		huh.NewOption("Register application", "register"),
		huh.NewOption("Back", "back")).Value(&selected)))
}

func (m *model) appsMenu() tea.Cmd {
	m.menu, m.back = m.appsMenu, m.home
	m.notice, m.context = "", ""
	c, err := config.Load(m.options.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.notice = "No configuration yet. Choose Add application from the main menu."
		} else {
			m.notice = clean(err.Error())
		}
	}
	choices := make([]huh.Option[string], 0, len(c.Apps)+1)
	slices.SortFunc(c.Apps, func(a, b config.App) int { return strings.Compare(a.Name, b.Name) })
	rows := make([][]tableCell, len(c.Apps))
	for i, app := range c.Apps {
		rows[i] = appRow(app, appGroups(c, app.Name))
	}
	header, keys := m.tableOptions(m.selectIndent(), []string{"APP", "STACK", "QUEUE", "SCHEDULER", "GROUPS", "DOMAIN"}, rows)
	for i, app := range c.Apps {
		choices = append(choices, huh.NewOption(keys[i], "app:"+app.Name))
	}
	choices = append(choices, huh.NewOption("Back", "back"))
	if len(c.Apps) == 0 && m.notice == "" {
		m.notice = "No apps registered. Choose Add application from the main menu."
	}
	selected := m.choice("Apps")
	return m.setForm("apps", "Apps", func() tea.Cmd {
		if strings.HasPrefix(selected, "app:") {
			for _, app := range c.Apps {
				if app.Name == strings.TrimPrefix(selected, "app:") {
					return m.appMenu(app)
				}
			}
		}
		return m.goBack()
	}, huh.NewGroup(huh.NewSelect[string]().Title(fmt.Sprintf("%d configured applications", len(c.Apps))).Description("Choose an app to manage; type to filter.\n"+header).Options(choices...).Value(&selected)))
}

func (m *model) serverMenu() tea.Cmd {
	m.menu, m.back = m.serverMenu, m.home
	m.notice, m.context = "", ""
	selected := m.choice("Server & credentials")
	return m.setForm("menu", "Server & credentials", func() tea.Cmd {
		switch selected {
		case "setup":
			return m.setupForm()
		case "update":
			return m.review(action{title: "Update server", args: []string{"update"}, note: "Refresh the Node.js and Redis repository keys, upgrade apt packages, remove unused packages, clean the apt cache, upgrade Caddy to the latest stable release, self-update Composer and upgrade global npm tools, Zsh, Oh My Zsh and both shell plugins. This updates the whole VPS."})
		case "git":
			return m.gitSetupForm()
		case "composer":
			return m.composerAuthForm()
		case "full-transfer":
			return m.fullTransferMenu()
		case "mysql-admin":
			return m.start(action{title: "MySQL admin · TablePlus", args: []string{"database", "--admin", "--show"}})
		case "redis-admin":
			return m.start(action{title: "Redis · TablePlus", args: []string{"database", "--redis-admin", "--show"}})
		case "panel":
			return m.panelMenu()
		}
		return m.home()
	}, huh.NewGroup(huh.NewSelect[string]().Title("Server actions").Description("Set up VPS guides you through GitHub, Composer and the TablePlus login.").Options(
		huh.NewOption("Set up VPS", "setup"),
		huh.NewOption("Update server", "update"),
		huh.NewOption("Backup & restore", "full-transfer"),
		huh.NewOption("GitHub key", "git"),
		huh.NewOption("Composer credentials", "composer"),
		huh.NewOption("MySQL admin · TablePlus", "mysql-admin"),
		huh.NewOption("Redis password · TablePlus", "redis-admin"),
		huh.NewOption("Web panel", "panel"),
		huh.NewOption("Back", "back")).Value(&selected)))
}

func (m *model) toolsMenu() tea.Cmd {
	m.menu, m.back = m.toolsMenu, m.home
	m.notice, m.context = "", ""
	selected := m.choice("Tools")
	return m.setForm("menu", "Tools", func() tea.Cmd {
		switch selected {
		case "deploy":
			return m.deployForm("")
		case "backup":
			return m.databaseBackupForm("")
		case "logs":
			return m.allLogsMenu()
		case "disk":
			return m.diskForm("")
		case "ports":
			return m.start(action{title: "Port reservations", args: []string{"ports"}})
		case "validate":
			return m.start(action{title: "Validate configuration", args: []string{"config", "validate"}})
		case "doctor":
			return m.start(action{title: "Check configuration and ports", args: []string{"doctor"}, note: "Checks reserved TCP ports and expected app services."})
		case "allocate":
			return m.review(action{title: "Reconcile ports", args: []string{"ports", "--allocate"}, note: "Reserve missing ports after configuration edits. Existing assignments stay fixed. Preview is unavailable."})
		}
		return m.home()
	}, huh.NewGroup(huh.NewSelect[string]().Title("Maintenance").Description("All-app operations first, then configuration and port checks.").Options(
		huh.NewOption("Deploy all applications", "deploy"),
		huh.NewOption("Back up databases", "backup"),
		huh.NewOption("Logs for all applications", "logs"),
		huh.NewOption("Disk usage for all applications", "disk"),
		huh.NewOption("Check configuration and ports", "doctor"),
		huh.NewOption("Validate configuration", "validate"),
		huh.NewOption("Port reservations", "ports"),
		huh.NewOption("Reconcile ports", "allocate"),
		huh.NewOption("Back", "back")).Value(&selected)))
}

func (m *model) appMenu(app config.App) tea.Cmd {
	m.menu, m.back = m.appDestination(app.Name, m.appMenu), m.appsMenu
	m.notice = ""
	m.context = clean(app.Domain + " · User: " + app.User)
	choices := []huh.Option[string]{
		huh.NewOption("Deploy", "deploy"), huh.NewOption("Roll back", "rollback"),
		huh.NewOption("Service status", "status"),
		huh.NewOption("Resource usage · live", "usage"),
		huh.NewOption("Restart services", "restart"), huh.NewOption("Read logs", "logs"),
		huh.NewOption("Edit .env", "edit-env"),
	}
	if app.Database.Enabled {
		choices = append(choices, huh.NewOption("Database", "database-menu"))
	}
	if app.Type == "laravel" {
		choices = append(choices, huh.NewOption("Artisan shell", "artisan-shell"))
	}
	choices = append(choices, huh.NewOption("More actions", "more"), huh.NewOption("Back", "back"))
	selected := m.choice(app.Name)
	return m.setForm("app", app.Name, func() tea.Cmd {
		return m.appAction(app, selected)
	}, huh.NewGroup(huh.NewSelect[string]().Title("Application actions").Options(choices...).Value(&selected)))
}

func (m *model) databaseMenu(app config.App) tea.Cmd {
	m.menu, m.back = m.appDestination(app.Name, m.databaseMenu), m.appDestination(app.Name, m.appMenu)
	selected := m.choice(app.Name + " / Database")
	return m.setForm("app", app.Name+" / Database", func() tea.Cmd {
		if selected == "back" {
			return m.goBack()
		}
		return m.appAction(app, selected)
	}, huh.NewGroup(huh.NewSelect[string]().Title("Database actions").Options(
		huh.NewOption("Show credentials", "credentials"),
		huh.NewOption("Back up", "database-backup"),
		huh.NewOption("Import SQL", "database-import"),
		huh.NewOption("Create / verify", "database"),
		huh.NewOption("Back", "back")).Value(&selected)))
}

func (m *model) moreAppMenu(app config.App) tea.Cmd {
	m.menu, m.back = m.appDestination(app.Name, m.moreAppMenu), m.appDestination(app.Name, m.appMenu)
	selected := m.choice(app.Name + " / More actions")
	return m.setForm("app", app.Name+" / More actions", func() tea.Cmd {
		if selected == "back" {
			return m.goBack()
		}
		return m.appAction(app, selected)
	}, huh.NewGroup(huh.NewSelect[string]().Title("Manage application").Options(
		huh.NewOption("Ubuntu user & paths", "user"),
		huh.NewOption("Edit settings", "edit"),
		huh.NewOption("Groups", "groups"),
		huh.NewOption("Clear logs", "clear-logs"),
		huh.NewOption("Disk usage", "disk"),
		huh.NewOption("Enable services", "enable"),
		huh.NewOption("Disable services", "disable"),
		huh.NewOption("Remove application", "remove"),
		huh.NewOption("Back", "back")).Value(&selected)))
}

func (m *model) appAction(app config.App, selected string) tea.Cmd {
	args := []string{selected, app.Name}
	switch selected {
	case "user":
		return m.appDetails(app)
	case "edit":
		return m.editMenu(app)
	case "groups":
		return m.appGroupsForm(app)
	case "edit-env":
		return m.openEnvironment(app.Name, false)
	case "clear-logs":
		return m.clearLogsForm(app.Name)
	case "disk":
		return m.diskForm(app.Name)
	case "back":
		return m.goBack()
	case "database-menu":
		return m.databaseMenu(app)
	case "artisan-shell":
		return m.artisanShell(app)
	case "more":
		return m.moreAppMenu(app)
	case "usage":
		return m.statsMonitor(app.Name)
	case "deploy":
		return m.deployForm(app.Name)
	case "rollback":
		return m.rollbackForm(app)
	case "logs":
		return m.readLogsForm(&app)
	case "restart":
		return m.serviceForm(app, selected)
	case "status":
		return m.start(action{title: app.Name + " / status", args: args})
	case "database-backup":
		return m.databaseBackupForm(app.Name)
	case "database-import":
		return m.databaseImportForm(app.Name)
	case "credentials":
		return m.review(action{title: "Show credentials: " + app.Name, args: []string{"database", app.Name, "--show"}, note: "Shows database passwords on this terminal. Copy them to the project's .env. Output clears when you leave."})
	case "remove":
		return m.removeForm(app)
	case "disable":
		return m.review(action{title: "Disable " + app.Name, args: args, note: "Stops services; the app's domains answer 503 until it is enabled again. Its files, database and ports are kept."})
	case "enable":
		return m.review(action{title: "Enable " + app.Name, args: args, note: "Start this app's configured services and enable its HTTPS site."})
	case "database":
		return m.review(action{title: "Verify database: " + app.Name, args: args, note: "Create or verify the managed database. Existing data and passwords are kept."})
	}
	return m.appMenu(app)
}

func (m *model) removeForm(app config.App) tea.Cmd {
	purge := false
	return m.setForm("form", "Remove "+app.Name, func() tea.Cmd {
		a := action{title: "Remove " + app.Name, args: []string{"remove", app.Name}, note: "Stops this app and removes its managed services, user, configuration and port reservations. Project files, uploads, home, database and credentials are kept."}
		if purge {
			a.title = "Fully delete " + app.Name
			a.args = append(a.args, "--purge", "--yes")
			a.note = "Permanently delete " + app.Directory + " (including .env and uploads), the app's home, managed database and DB user, credentials, deployment history, services, configuration and port reservations. This cannot be undone. Shared server tools, shared Composer/Git credentials, self-managed databases and separately exported backups stay."
		}
		return m.review(a)
	}, huh.NewGroup(huh.NewSelect[bool]().Title("What should be removed?").Description("Keep your data, or permanently delete it.\nExample: keep files and the database to use them later.").Options(
		huh.NewOption("Remove services; keep data (default)", false),
		huh.NewOption("Permanently delete app and data", true)).Value(&purge)))
}

func (m *model) serviceForm(app config.App, command string) tea.Cmd {
	choices := []huh.Option[string]{huh.NewOption("All services", "")}
	web := "web"
	if app.Type == "nuxt" {
		web = "nuxt"
	} else if app.Web.Driver == "octane" {
		web = "octane"
	}
	choices = append(choices, huh.NewOption("Web / "+web, web))
	if app.Queue.Workers > 0 {
		choices = append(choices, huh.NewOption("Queue workers", "queue"))
	}
	if app.Scheduler.Enabled {
		choices = append(choices, huh.NewOption("Scheduler", "scheduler"))
	}
	if app.Nightwatch.Enabled {
		choices = append(choices, huh.NewOption("Nightwatch", "nightwatch"))
	}
	if app.InertiaSSR.Enabled {
		choices = append(choices, huh.NewOption("Inertia SSR", "inertia-ssr"))
	}
	if app.Reverb.Enabled() {
		choices = append(choices, huh.NewOption("Reverb", "reverb"))
	}
	var selected string
	return m.setForm("form", command+" / "+app.Name, func() tea.Cmd {
		args := []string{command, app.Name}
		if command == "logs" && app.Name == "clear" {
			args = []string{"logs", "--", app.Name}
		}
		if selected != "" {
			args = append(args, selected)
		}
		a := action{title: command + " / " + app.Name, args: args}
		if command == "logs" {
			a.note = "Recent journal snapshot · r refresh · CLI --follow streams journals."
			return m.start(a)
		}
		return m.review(a)
	}, huh.NewGroup(huh.NewSelect[string]().Title("Which services?").Description("Choose one service, or all services for this app.\nExample: the web service serving visitors.").Options(choices...).Value(&selected)))
}
func (m *model) deployForm(name string) tea.Cmd {
	var noPull bool
	title := "Deploy " + name
	if name == "" {
		title = "Deploy all applications"
	}
	return m.setForm("form", title, func() tea.Cmd {
		args := []string{"deploy"}
		if name == "" {
			args = append(args, "--all")
		} else {
			args = append(args, name)
		}
		if noPull {
			args = append(args, "--no-pull")
		}
		note := "Builds a new release while the current one keeps serving, then switches to it. If it fails its health check, the previous release serves again. A failed build changes nothing visitors see."
		if c, err := config.Load(m.options.ConfigPath); err == nil {
			for _, app := range c.Apps {
				if app.Type == "laravel" && (name == "" || app.Name == name) {
					note += " Laravel apps show a 503 maintenance page only while pending database migrations run."
					break
				}
			}
		}
		return m.review(action{title: title, args: args, note: note})
	}, huh.NewGroup(huh.NewSelect[bool]().Title("Source code").Description("Pull your latest committed code, or deploy the current files.\nExample: current checkout for a first deployment after cloning.").Options(huh.NewOption("Pull latest code", false), huh.NewOption("Rebuild the deployed code", true)).Value(&noPull)))
}

// rollbackForm serves an earlier release again: the previous one by default.
func (m *model) rollbackForm(app config.App) tea.Cmd {
	choices := []huh.Option[string]{huh.NewOption("Previous release", "")}
	if m.options.ReleaseChoices != nil {
		live, others, err := m.options.ReleaseChoices(app.Name)
		notice := ""
		switch {
		case err != nil:
			notice = err.Error()
		case live == "":
			notice = app.Name + " has no releases yet; deploy it first."
		case len(others) == 0:
			notice = app.Name + " has no earlier release to roll back to."
		}
		if notice != "" {
			cmd := m.appMenu(app)
			m.notice = notice
			return cmd
		}
		choices = choices[:0]
		for _, id := range others {
			label := id
			if built, err := release.Time(id); err == nil {
				label = built.Local().Format("2006-01-02 15:04") + " · commit " + id[len(id)-12:]
			}
			if id > live {
				label += " · newer"
			}
			choices = append(choices, huh.NewOption(label, id))
		}
	}
	var selected string
	return m.setForm("form", "Roll back "+app.Name, func() tea.Cmd {
		args := []string{"rollback", app.Name}
		if selected != "" {
			args = append(args, "--release", selected)
		}
		return m.review(action{title: "Roll back " + app.Name, args: args, note: "Serves the chosen release again and restarts its services. The database is not changed: migrations from newer releases stay applied."})
	}, huh.NewGroup(huh.NewSelect[string]().Title("Release to serve").Description("Releases kept on this server, newest first.\nExample: the release before today's deployment.").Options(choices...).Value(&selected)))
}
func (m *model) review(a action) tea.Cmd {
	if m.form != nil && m.page == "form" {
		groups, focused, next, back := m.groups, m.form.GetFocusedField(), m.next, m.back
		page, title, context := m.page, m.title, m.context
		m.back = func() tea.Cmd {
			m.context = context
			cmds := []tea.Cmd{m.setForm(page, title, next, groups...)}
			m.back = back
			// A completed huh form no longer renders. Rebuild it with the same
			// fields and return to the field the user just submitted.
			for i := 0; i < len(groups) && m.form.GetFocusedField() != focused; i++ {
				cmds = append(cmds, m.form.NextGroup())
			}
			return tea.Sequence(cmds...)
		}
	} else {
		m.back = m.menu
	}
	m.current = a
	m.page, m.title, m.form, m.approved, m.notice = "confirm", "Review · "+a.title, nil, false, ""
	description := a.note
	if description == "" {
		description = "Run this action?"
	}
	if m.options.DryRun {
		description += "\n\nPreview only; no host changes."
	}
	m.reviewText = clean(description)
	m.viewport.SetContent(ansi.Wrap(m.reviewText, m.bodyWidth(), ""))
	m.viewport.SetHeight(max(3, m.bodyHeight()-2))
	m.viewport.GotoTop()
	return nil
}
func (m *model) start(a action) tea.Cmd {
	// Return to the originating menu after execution, never to a retained
	// credential form or a confirmation that could repeat the command.
	m.back = m.menu
	a.args = append([]string(nil), a.args...)
	m.current = a
	m.current.run = nil
	m.page, m.title, m.form, m.output, m.result, m.busy = "output", a.title, nil, "", nil, true
	m.groups = nil
	m.next = nil
	m.lineLength = 0
	m.notice, m.context = "", ""
	m.events = make(chan event, 32)
	m.viewport.SetHeight(m.bodyHeight() - 1)
	m.viewport.SetContent("")
	runner, ch, args := m.options.RunCommand, m.events, a.args
	// Only one operation is active. Completion is sent after all output, in order.
	go func() {
		var err error
		if a.run != nil {
			err = a.run(streamWriter{ch})
		} else {
			err = runner(args, streamWriter{ch})
		}
		ch <- event{done: true, err: err}
	}()
	return tea.Batch(waitEvent(ch), m.spinner.Tick)
}
func (m *model) Update(msg tea.Msg) (updated tea.Model, cmd tea.Cmd) {
	defer func() { cmd = tea.Batch(cmd, m.resizeLayout()) }()
	// Measurements and timers are always routed; keys only on a usable monitor.
	if _, key := msg.(tea.KeyPressMsg); !key || (m.page == "stats" && m.width >= 48 && m.height >= 16) {
		if cmd, handled := m.updateStats(msg); handled {
			return m, cmd
		}
	}
	switch msg := msg.(type) {
	case artisanShellFinished:
		m.busy = false
		if msg.err != nil {
			return m, m.workflowError("Artisan shell: "+msg.name, msg.err)
		}
		return m, m.appDestination(msg.name, m.appMenu)()
	case editorFinished:
		if msg.err != nil {
			return m, m.workflowError("Edit .env: "+msg.name, msg.err)
		}
		if !msg.initial {
			changed, err := msg.changed()
			if err != nil {
				return m, m.workflowError("Check .env: "+msg.name, err)
			}
			if !changed {
				m.busy = false
				cmd := m.appDestination(msg.name, m.appMenu)()
				m.notice = "No .env changes; deployment skipped."
				return m, cmd
			}
		}
		return m, m.firstDeploy(msg.name)
	case tea.BackgroundColorMsg:
		m.dark = msg.IsDark()
		m.spinner.Style = colors(m.dark).accent
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		if m.page == "confirm" || m.page == "details" {
			m.viewport.SetContent(ansi.Wrap(m.reviewText, m.bodyWidth(), ""))
		}
	case event:
		if msg.done {
			m.busy, m.result = false, msg.err
			m.notice = ""
			if msg.err != nil {
				m.current.after, m.current.continueWith = nil, nil
				m.appendOutput("\nError: " + clean(msg.err.Error()) + "\n")
				m.viewport.GotoBottom()
			} else if !m.options.DryRun {
				if after := m.current.after; after != nil {
					m.current.after = nil
					return m, after()
				}
				if m.current.continueWith != nil {
					m.viewport.GotoBottom()
					return m, nil
				}
				if hint := nextStep(m.current.args); hint != "" {
					m.appendOutput("\nNext: " + hint + "\n")
					m.viewport.GotoBottom()
				}
			}
			return m, nil
		}
		bottom := m.viewport.AtBottom()
		if msg.table != nil {
			m.appendTable(*msg.table)
		} else {
			m.appendOutput(clean(msg.text))
		}
		if bottom {
			m.viewport.GotoBottom()
		}
		return m, waitEvent(m.events)
	case tea.KeyPressMsg:
		key := msg.String()
		// Escape clears a menu search before it navigates away.
		if key == "esc" && m.width >= 48 && m.height >= 16 {
			if cmd, cleared := m.clearSearch(msg); cleared {
				return m, cmd
			}
		}
		if key == "ctrl+c" || key == "esc" {
			if m.busy {
				m.notice = "Command is still running. Wait for completion before leaving."
				return m, nil
			}
			if m.page == "home" {
				return m, tea.Quit
			}
			return m, m.goBack()
		}
		if m.width < 48 || m.height < 16 {
			return m, nil
		}
		if m.noSearchMatch() {
			// Empty filtered lists have no cursor to move or action to submit.
			switch key {
			case "up", "down", "home", "end", "pgup", "pgdown", "ctrl+p", "ctrl+n", "ctrl+k", "ctrl+j", "ctrl+u", "ctrl+d", "enter", "tab":
				return m, nil
			case "space":
				if _, ok := m.form.GetFocusedField().(*huh.MultiSelect[string]); ok {
					return m, nil
				}
			}
		}
		if m.page == "details" && key == "enter" {
			return m, m.goBack()
		}
		if m.page == "output" && !m.busy && key == "enter" {
			if next := m.current.continueWith; next != nil && m.result == nil && !m.options.DryRun {
				m.current.continueWith = nil
				return m, next()
			}
			return m, m.goBack()
		}
		if m.page == "output" && !m.busy && key == "r" && isLogView(m.current.args) {
			return m, m.start(m.current)
		}
		if m.page == "output" || m.page == "confirm" || m.page == "details" {
			switch key {
			case "home":
				m.viewport.GotoTop()
				return m, nil
			case "end":
				m.viewport.GotoBottom()
				return m, nil
			}
		}
		if m.page == "confirm" {
			switch key {
			case "left", "right", "tab", "shift+tab":
				m.approved = !m.approved
				return m, nil
			case "y":
				m.approved = true
				return m, nil
			case "n":
				m.approved = false
				return m, nil
			case "enter":
				if m.approved {
					return m, m.start(m.current)
				}
				return m, m.goBack()
			}
		}
	}
	if m.page == "stats" {
		var cmd tea.Cmd
		if m.stats != nil && !m.stats.loaded {
			m.spinner, cmd = m.spinner.Update(msg)
		}
		return m, cmd
	}
	if m.page == "output" || m.page == "confirm" || m.page == "details" {
		var cmd tea.Cmd
		if m.busy {
			m.spinner, cmd = m.spinner.Update(msg)
		}
		var scroll tea.Cmd
		m.viewport, scroll = m.viewport.Update(msg)
		return m, tea.Batch(cmd, scroll)
	}
	if m.form != nil {
		var search tea.Cmd
		if key, ok := msg.(tea.KeyPressMsg); ok {
			search = m.searchKey(key)
		}
		updated, cmd := m.form.Update(msg)
		m.form = updated.(*huh.Form)
		if m.form.State == huh.StateCompleted {
			m.remember()
			return m, m.next()
		}
		if m.form.State == huh.StateAborted {
			return m, m.goBack()
		}
		return m, tea.Batch(search, cmd)
	}
	return m, nil
}
func (m *model) View() tea.View {
	palette := colors(m.dark)
	muted, danger, success := palette.muted, palette.danger, palette.success
	width := m.bodyWidth()
	header := palette.badge.Render("abr") + muted.Render("  "+m.options.Version)
	if m.options.DryRun {
		preview := palette.preview.Render("Preview")
		header += strings.Repeat(" ", max(1, width-lipgloss.Width(header)-lipgloss.Width(preview))) + preview
	}
	var body string
	footer := m.footer()
	if m.width < 48 || m.height < 16 {
		body = "Resize the terminal to at least 48 × 16.\nEsc / Ctrl+C goes back or quits when idle."
	} else if m.page == "stats" && m.stats != nil {
		body = m.statsBody(m.bodyHeight())
	} else if m.page == "details" {
		body = m.viewport.View()
	} else if m.page == "output" {
		status := m.spinner.View() + palette.info.Render(" Running…")
		if !m.busy {
			if m.result != nil {
				status = danger.Render("✗ Command failed · error shown below")
				if len(m.current.args) > 0 && m.current.args[0] == "doctor" {
					status = danger.Render("✗ Checks need attention · details below")
				}
			} else if m.options.DryRun {
				status = palette.warning.Render("✓ Preview finished")
			} else {
				status = success.Render("✓ Command completed")
				if len(m.current.args) > 0 && m.current.args[0] == "doctor" {
					status = success.Render("✓ Checks passed")
				}
			}
		}
		body = lipgloss.NewStyle().Width(width).Render(status) + "\n" + m.viewport.View()
	} else if m.page == "confirm" {
		button := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF"))
		cancel, run := muted.Render("  Cancel  "), muted.Render("  Run command  ")
		if m.approved {
			run = button.Background(lipgloss.Color("#1F8A55")).Render("[ Run command ]")
		} else {
			cancel = button.Background(lipgloss.Color("#5B5BD6")).Render("[ Cancel ]")
		}
		body = m.viewport.View() + "\n\n" + cancel + "    " + run
	} else {
		body = m.colorRows(m.form.View())
	}
	if m.notice != "" {
		body = palette.info.Render(ansi.Truncate("› "+m.notice, width, "…")) + "\n" + body
	}
	if m.context != "" && m.page == "app" {
		lines := strings.Split(m.context, "\n")
		for i := range lines {
			lines[i] = ansi.Truncate(lines[i], width, "…")
		}
		body = palette.info.Render(strings.Join(lines, "\n")) + "\n\n" + body
	}
	body = lipgloss.NewStyle().Height(m.contentHeight()).MaxHeight(m.contentHeight()).Render(body)
	content := header + "\n\n" + palette.title(m.title, width) + "\n" + body + "\n" + palette.hints(footer)
	// Keep every screen within the terminal, including long paths and failures.
	content = lipgloss.NewStyle().Width(width).MaxWidth(width).Height(max(1, m.height-2)).MaxHeight(max(1, m.height-2)).Render(content)
	v := tea.NewView(lipgloss.NewStyle().Padding(1, 2).MaxWidth(m.width).MaxHeight(m.height).Render(content))
	v.AltScreen = true
	return v
}

func nextStep(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "deploy":
		if slices.Contains(args, "--group") {
			return "Choose the group's Service status to check every app in it."
		}
	case "group":
		return "Choose Groups from the main menu to reorder apps or deploy a group."
	case "backup":
		if slices.Contains(args, "--transfer") {
			return "Check the archives on your backup server and test a restore on a disposable server."
		}
		if len(args) > 1 && args[1] == "configure" {
			return "Install the displayed public key on the backup server if using keys, then choose Test backup destination to confirm the server fingerprint and check access."
		}
		if len(args) > 1 && args[1] == "host-key" {
			return "Compare the fingerprint with the backup server's console before confirming trust."
		}
		if len(args) > 1 && (args[1] == "test" || args[1] == "trust") {
			return "Choose Back up apps to transfer one archive at a time to the verified destination."
		}
		if len(args) > 1 && args[1] == "status" {
			return "Choose Backup schedules to set many apps at once, or an app's Edit settings > Backups."
		}
		if slices.Contains(args, "--local") {
			return "Copy the private archives off this server; a lost server loses them too."
		}
		return "Copy the private backup archive to storage outside this VPS."
	case "restore":
		if slices.Contains(args, "--name") {
			return "Open the app by its new name to check it, point its domains at this server, and keep the old server’s workers stopped."
		}
		return "Check the restored apps, point DNS at this server, and keep the old server’s workers stopped."
	case "edit":
		if slices.Contains(args, "--backup-schedule") {
			return "Backups now run automatically when due. Choose Backup & restore > Backup status to check results."
		}
		return "Choose Deploy to apply saved settings. Database credentials and data are retained when a component is disabled."
	case "disk":
		return "Choose Disk usage again and Refresh now for a new app scan. Clear logs from More actions or Tools when needed."
	case "logs":
		if len(args) > 1 && args[1] == "clear" {
			return "Choose Read logs to inspect app activity. New file logs continue to be written by the app."
		}
	case "setup":
		return "Open Server & credentials to set up the GitHub key, then clone your project. MySQL admin shows your TablePlus login."
	case "update":
		return "Open an app’s Service status to check its services, then deploy when ready."
	case "git":
		return "Add the public key to GitHub Settings → SSH and GPG keys, then choose Add application → Clone application."
	case "clone":
		return "Choose Add application → Register application and use the same app name. Its project path is automatic."
	case "register":
		if slices.Contains(args, "--config-only") {
			return "Register on the VPS before deploying; this saved local configuration only."
		}
		kind := slices.Index(args, "--type")
		if (kind >= 0 && kind+1 < len(args) && args[kind+1] == "nuxt") || slices.Contains(args, "--no-database") {
			return "Prepare the project's .env, then choose Deploy from its app menu."
		}
		return "Prepare the project's .env. Copy database values from the app's Database menu, then choose Deploy."
	case "composer":
		return "Choose Deploy for your app. Saved credentials are reused automatically."
	case "database":
		if slices.Contains(args, "--admin") {
			return "In TablePlus choose MySQL with SSH, use the database values above and your existing VPS SSH login."
		}
		if slices.Contains(args, "--redis-admin") {
			return "In TablePlus choose Redis with SSH, leave the user blank, paste the password and use your existing VPS SSH login."
		}
		if len(args) > 1 && args[1] == "backup" {
			return "Copy the SQL backups to storage outside this VPS."
		}
		if len(args) > 1 && args[1] == "import" {
			return "Check the restored data, then enable the app's services."
		}
		return "Copy the database values into the project's .env before deploying."
	}
	return ""
}

func (m *model) appendOutput(s string) {
	// Bound line length too: soft wrapping one huge subprocess line is expensive.
	var text strings.Builder
	for _, r := range s {
		if r == '\n' {
			m.lineLength = 0
		} else {
			if m.lineLength >= 256 {
				text.WriteByte('\n')
				m.lineLength = 0
			}
			m.lineLength++
		}
		text.WriteRune(r)
	}
	m.addOutput(text.String())
}

// appendTable draws a table on its own lines; cells are sanitized when drawn.
func (m *model) appendTable(t table.Table) {
	if m.lineLength > 0 {
		m.output += "\n"
	}
	m.lineLength = 0
	m.addOutput(table.Render(t, table.Colors(m.dark), m.bodyWidth()) + "\n")
}

func (m *model) addOutput(s string) {
	m.output += s
	if len(m.output) > outputLimit {
		const omitted = "[Earlier output omitted]\n"
		cut := len(m.output) - outputLimit + len(omitted)
		// Cut at a line boundary so no colored line loses its escape sequence.
		if i := strings.IndexByte(m.output[cut:], '\n'); i >= 0 {
			cut += i + 1
		} else {
			for cut < len(m.output) && !utf8.RuneStart(m.output[cut]) {
				cut++
			}
		}
		m.output = omitted + m.output[cut:]
	}
	m.viewport.SetContent(m.output)
}
