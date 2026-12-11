package tui

import (
	"errors"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"

	"abr/internal/config"
)

// panelMenu enables the web panel, or manages it once it is enabled.
func (m *model) panelMenu() tea.Cmd {
	m.menu, m.back = m.panelMenu, m.serverMenu
	m.notice, m.context = "", ""
	c, err := config.Load(m.options.ConfigPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		cmd := m.serverMenu()
		m.notice = clean(err.Error())
		return cmd
	}
	if c.Panel.Domain == "" {
		return m.panelEnableForm()
	}
	m.context = clean("https://" + c.Panel.Domain)
	selected := m.choice("Web panel")
	return m.setForm("menu", "Web panel", func() tea.Cmd {
		switch selected {
		case "status":
			return m.start(action{title: "Web panel status", args: []string{"panel", "status"}})
		case "reset":
			return m.review(action{title: "New sign-in link", args: []string{"panel", "reset"}, note: "Print a one-hour link to choose a new username, password and authenticator. Finishing it replaces the current sign-in and signs out every browser. Use it when you lost your authenticator."})
		case "disable":
			return m.panelDisableForm()
		}
		return m.serverMenu()
	}, huh.NewGroup(huh.NewSelect[string]().Title("Web panel").Description("Manage apps and the server in a browser, with live output, charts and Telegram alerts.").Options(
		huh.NewOption("Status", "status"),
		huh.NewOption("New sign-in link", "reset"),
		huh.NewOption("Disable", "disable"),
		huh.NewOption("Back", "back")).Value(&selected)))
}

func (m *model) panelEnableForm() tea.Cmd {
	var domain string
	return m.setForm("form", "Web panel", func() tea.Cmd {
		domain = strings.ToLower(strings.TrimSpace(domain))
		return m.review(action{title: "Enable web panel", args: []string{"panel", "enable", "--domain", domain}, note: "Serve the panel at https://" + domain + " through Caddy, protected by a password, an authenticator app and Fail2ban. Then open the printed one-hour link to choose your sign-in."})
	}, huh.NewGroup(textInput("Panel domain", "Its own domain for the panel. Point its DNS to this server first.", "panel.example.com", &domain).Validate(func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("Enter the panel's domain, such as panel.example.com")
		}
		return panelDomain(s)
	})))
}

func (m *model) panelDisableForm() tea.Cmd {
	purge := false
	return m.setForm("form", "Disable web panel", func() tea.Cmd {
		a := action{title: "Disable web panel", args: []string{"panel", "disable"}, note: "Stop the panel and remove its service, Caddy site and Fail2ban jail. Its sign-in, history and settings are kept for enabling it again. Running jobs finish."}
		if purge {
			a.title = "Disable web panel and delete its data"
			a.args = append(a.args, "--purge", "--yes")
			a.note = "Stop and remove the panel, and permanently delete its sign-in, sessions, job history, usage history, audit log and Telegram settings. Apps are not affected. This cannot be undone."
		}
		return m.review(a)
	}, huh.NewGroup(huh.NewSelect[bool]().Title("What should be removed?").Description("Keep the panel's data, or permanently delete it.\nExample: keep it to enable the panel again later.").Options(
		huh.NewOption("Disable; keep its data (default)", false),
		huh.NewOption("Disable and delete its data", true)).Value(&purge)))
}

func panelDomain(s string) error {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return nil
	}
	return config.ValidatePanelDomain(s)
}
