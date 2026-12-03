package tui

import (
	"fmt"
	"io"

	"abr/internal/config"
	"abr/internal/laravellog"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
)

func isLogView(args []string) bool {
	return len(args) > 0 && (args[0] == "errors" || args[0] == "logs" && (len(args) == 1 || args[1] != "clear"))
}

func (m *model) allLogsMenu() tea.Cmd {
	m.menu, m.back = m.allLogsMenu, m.toolsMenu
	selected := m.choice("All applications / Logs")
	return m.setForm("menu", "All applications / Logs", func() tea.Cmd {
		switch selected {
		case "read":
			return m.readLogsForm(nil)
		case "clear":
			return m.clearLogsForm("")
		}
		return m.goBack()
	}, huh.NewGroup(huh.NewSelect[string]().Title("Log actions").Description("Read logs together, or clear selected file logs.").Options(
		huh.NewOption("Read logs", "read"),
		huh.NewOption("Clear logs", "clear"),
		huh.NewOption("Back", "back")).Value(&selected)))
}

func (m *model) readLogsForm(app *config.App) tea.Cmd {
	kind := "journal"
	title := "Read logs / all applications"
	if app != nil {
		title = "Read logs / " + app.Name
	}
	choices := []huh.Option[string]{
		huh.NewOption("Service journals", "journal"),
		huh.NewOption("Application file logs", "application"),
		huh.NewOption("Deployment file logs", "deployment"),
		huh.NewOption("Deployment history · results and times", "history")}
	if app == nil || app.Type == "laravel" {
		// Errors first: the usual reason to open a Laravel app's logs.
		kind = "errors"
		choices = append([]huh.Option[string]{huh.NewOption("Laravel errors · grouped, newest first", "errors")}, choices...)
	}
	return m.setForm("form", title, func() tea.Cmd {
		if kind == "errors" {
			if app == nil {
				return m.start(action{title: "Laravel errors / all applications", args: []string{"errors", "--all"}, note: "Errors of the last 7 days · r refresh · Output clears when you leave."})
			}
			return m.laravelErrors(*app)
		}
		if kind == "journal" && app != nil {
			return m.serviceForm(*app, "logs")
		}
		args := []string{"logs"}
		if app == nil {
			args = append(args, "--all")
		} else {
			args = append(args, app.Name)
		}
		args = append(args, "--type", kind)
		if app != nil && app.Name == "clear" {
			args = []string{"logs", "--type", kind, "--", app.Name}
		}
		return m.start(action{title: title, args: args, note: "Recent log snapshot · r refresh · Output clears when you leave."})
	}, huh.NewGroup(huh.NewSelect[string]().Title("Which logs?").Description("Choose the log source; all-app file logs are labeled by app and file.\nExample: Laravel errors groups repeats in storage/logs/laravel.log.").Options(choices...).Value(&kind)))
}

// laravelErrors loads the app's grouped errors, then lists them to choose one.
func (m *model) laravelErrors(app config.App) tea.Cmd {
	title := "Laravel errors / " + app.Name
	summary := action{title: title, args: []string{"errors", app.Name}, note: "Errors of the last 7 days · r refresh · Output clears when you leave."}
	load := m.options.LaravelErrors
	if load == nil || m.options.DryRun {
		return m.start(summary)
	}
	var groups []laravellog.Group
	loading := summary
	loading.run = func(io.Writer) (err error) {
		groups, err = load(app.Name)
		return err
	}
	loading.after = func() tea.Cmd {
		if len(groups) == 0 {
			return m.start(summary) // Says what was searched and found nothing.
		}
		return m.errorList(app, groups)
	}
	return m.start(loading)
}

func (m *model) errorList(app config.App, groups []laravellog.Group) tea.Cmd {
	m.menu = func() tea.Cmd { return m.errorList(app, groups) }
	m.back = m.appDestination(app.Name, m.appMenu)
	m.context = clean(app.Domain + " · User: " + app.User)
	options := make([]huh.Option[string], 0, len(groups)+1)
	// The cursor and border take 6 columns and the count and time 20; the
	// rest of one line goes to the error and up to 2/5 of it to its place.
	rest := max(30, m.bodyWidth()-26)
	for _, g := range groups {
		title := g.Title()
		if g.New {
			title = "NEW · " + title
		}
		where := ""
		if g.Location != "" {
			where = "  · " + laravellog.Short(g.Location, rest*2/5)
		}
		label := fmt.Sprintf("%5d× %s  %s%s", g.Count, g.Last.Local().Format("01-02 15:04"), laravellog.Short(title, rest-len([]rune(where))), where)
		options = append(options, huh.NewOption(clean(label), g.ID))
	}
	options = append(options, huh.NewOption("Back", "back"))
	selected := ""
	return m.setForm("menu", app.Name+" / Laravel errors", func() tea.Cmd {
		if selected == "back" {
			return m.goBack()
		}
		return m.start(action{title: app.Name + " / error " + selected, args: []string{"errors", app.Name, selected}, note: "r refresh · Output clears when you leave."})
	}, huh.NewGroup(huh.NewSelect[string]().Title(fmt.Sprintf("%d distinct errors in the last 7 days", len(groups))).Description("Newest first with count and place; type to search. Choose one for its stack trace.\nExample: NEW marks errors that began after the last deployment.").Options(options...).Value(&selected)))
}

func (m *model) clearLogsForm(name string) tea.Cmd {
	kind := "all"
	title := "Clear logs / " + name
	if name == "" {
		title = "Clear logs / all applications"
	}
	return m.setForm("form", title, func() tea.Cmd {
		args := []string{"logs", "clear"}
		if name == "" {
			args = append(args, "--all")
		} else {
			args = append(args, name)
		}
		args = append(args, "--type", kind, "--yes")
		return m.review(action{title: title, args: args, note: "Permanently empty the selected *.log files in place. Application logs are in storage/logs (Laravel) and logs; deployment logs are in Abr's per-app deployment directory. Log contents cannot be recovered. Shared service journals, deployment history, uploads and databases are kept."})
	}, huh.NewGroup(huh.NewSelect[string]().Title("Which logs?").Description("Choose which file logs to empty.\nExample: application logs to clear Laravel's laravel.log.").Options(
		huh.NewOption("Application and deployment logs", "all"),
		huh.NewOption("Application logs only", "application"),
		huh.NewOption("Deployment logs only", "deployment")).Value(&kind)))
}
