package panel

import (
	"fmt"
	"html/template"
)

// icons are 24×24 stroke icons drawn inline, so the panel loads no icon
// fonts or external images.
var icons = map[string]string{
	"home":     `<rect x="3" y="3" width="7" height="9" rx="1.5"/><rect x="14" y="3" width="7" height="5" rx="1.5"/><rect x="14" y="12" width="7" height="9" rx="1.5"/><rect x="3" y="16" width="7" height="5" rx="1.5"/>`,
	"apps":     `<path d="M12 2.5 3 7l9 4.5L21 7z"/><path d="m3 12 9 4.5 9-4.5"/><path d="m3 17 9 4.5 9-4.5"/>`,
	"groups":   `<rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/><path d="M6.5 10v4a3 3 0 0 0 3 3H14"/>`,
	"monitor":  `<path d="M3 12h4l3-8 4 16 3-8h4"/>`,
	"jobs":     `<path d="m4 7 3 3-3 3"/><path d="M10 15h6"/><rect x="2" y="3" width="20" height="18" rx="3"/>`,
	"server":   `<rect x="3" y="3" width="18" height="7" rx="2"/><rect x="3" y="14" width="18" height="7" rx="2"/><path d="M7 6.5h.01M7 17.5h.01"/>`,
	"backup":   `<rect x="3" y="4" width="18" height="5" rx="1.5"/><path d="M5 9v9a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V9"/><path d="M10 13h4"/>`,
	"settings": `<path d="M4 6h10M18 6h2M4 12h4M12 12h8M4 18h12M20 18h0"/><circle cx="16" cy="6" r="2"/><circle cx="10" cy="12" r="2"/><circle cx="18" cy="18" r="2"/>`,
	"shield":   `<path d="M12 3 5 6v5c0 4.5 3 8.5 7 10 4-1.5 7-5.5 7-10V6z"/><path d="m9 12 2 2 4-4"/>`,
	"logout":   `<path d="M15 4h3a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2h-3"/><path d="M10 17l-5-5 5-5"/><path d="M5 12h11"/>`,
	"plus":     `<path d="M12 5v14M5 12h14"/>`,
	"deploy":   `<path d="M12 15V3"/><path d="m7 8 5-5 5 5"/><path d="M5 15v4a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-4"/>`,
	"restart":  `<path d="M20 12a8 8 0 1 1-2.34-5.66L20 8.5"/><path d="M20 3.5v5h-5"/>`,
	"rollback": `<path d="M9 14 4 9l5-5"/><path d="M4 9h11a5 5 0 0 1 0 10h-3"/>`,
	"logs":     `<path d="M8 6h12M8 12h12M8 18h8"/><path d="M4 6h.01M4 12h.01M4 18h.01"/>`,
	"bug":      `<rect x="7" y="8" width="10" height="12" rx="5"/><path d="M12 12v8M9 4l1.5 2M15 4l-1.5 2M4 11h3M17 11h3M4 17h3M17 17h3"/>`,
	"key":      `<circle cx="8" cy="15" r="4"/><path d="m11 12 9-9M17 6l2 2M15 8l2 2"/>`,
	"database": `<ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v14c0 1.7 3.6 3 8 3s8-1.3 8-3V5"/><path d="M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3"/>`,
	"terminal": `<path d="m5 8 4 4-4 4"/><path d="M12 17h7"/>`,
	"external": `<path d="M14 4h6v6"/><path d="M20 4 11 13"/><path d="M18 14v4a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h4"/>`,
	"check":    `<path d="m5 12 5 5 9-10"/>`,
	"x":        `<path d="M6 6l12 12M18 6 6 18"/>`,
	"alert":    `<path d="M12 4 2.5 20h19z"/><path d="M12 10v4M12 17h.01"/>`,
	"info":     `<circle cx="12" cy="12" r="9"/><path d="M12 11v5M12 8h.01"/>`,
	"right":    `<path d="m9 6 6 6-6 6"/>`,
	"down":     `<path d="m6 9 6 6 6-6"/>`,
	"up":       `<path d="m6 15 6-6 6 6"/>`,
	"copy":     `<rect x="8" y="8" width="12" height="12" rx="2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2"/>`,
	"more":     `<circle cx="5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/>`,
	"branch":   `<circle cx="6" cy="5" r="2"/><circle cx="6" cy="19" r="2"/><circle cx="18" cy="7" r="2"/><path d="M6 7v10"/><path d="M18 9c0 5-6 4-11.5 8.5"/>`,
	"clock":    `<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>`,
	"cpu":      `<rect x="6" y="6" width="12" height="12" rx="2"/><rect x="9.5" y="9.5" width="5" height="5" rx="1"/><path d="M9 2v3M15 2v3M9 19v3M15 19v3M2 9h3M2 15h3M19 9h3M19 15h3"/>`,
	"memory":   `<rect x="2" y="7" width="20" height="10" rx="2"/><path d="M6 11v2M10 11v2M14 11v2M18 11v2M6 17v3M18 17v3"/>`,
	"disk":     `<rect x="2" y="13" width="20" height="8" rx="2"/><path d="M5.5 13 8 4h8l2.5 9"/><path d="M6 17h.01M10 17h.01"/>`,
	"play":     `<path d="M7 4v16l13-8z"/>`,
	"stop":     `<rect x="6" y="6" width="12" height="12" rx="1.5"/>`,
	"trash":    `<path d="M4 7h16M10 11v6M14 11v6M6 7l1 12a2 2 0 0 0 2 2h6a2 2 0 0 0 2-2l1-12M9 7V4h6v3"/>`,
	"eye":      `<path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>`,
	"refresh":  `<path d="M3 12a9 9 0 0 1 15.5-6.2L21 8"/><path d="M21 3v5h-5"/><path d="M21 12a9 9 0 0 1-15.5 6.2L3 16"/><path d="M3 21v-5h5"/>`,
	"globe":    `<circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3c2.5 2.7 3.8 5.7 3.8 9s-1.3 6.3-3.8 9c-2.5-2.7-3.8-5.7-3.8-9S9.5 5.7 12 3z"/>`,
	"user":     `<circle cx="12" cy="8" r="4"/><path d="M4 21c1-4 4.5-6 8-6s7 2 8 6"/>`,
	"link":     `<path d="M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1"/>`,
	"bell":     `<path d="M6 16V11a6 6 0 0 1 12 0v5l2 2H4z"/><path d="M10 21h4"/>`,
	"lock":     `<rect x="4" y="10" width="16" height="11" rx="2"/><path d="M8 10V7a4 4 0 0 1 8 0v3"/>`,
	"tools":    `<path d="M14.5 6.5a4 4 0 0 1 5-5l-3 3 .5 2.5 2.5.5 3-3a4 4 0 0 1-5 5L8 19a2 2 0 0 1-3-3z"/>`,
	"menu":     `<path d="M4 7h16M4 12h16M4 17h16"/>`,
	"wave":     `<path d="M2 12c2-4 4-4 6 0s4 4 6 0 4-4 6 0"/>`,
	"cloud":    `<path d="M7 18a5 5 0 1 1 .9-9.9A6 6 0 0 1 19 10a4 4 0 0 1-1 8z"/>`,
	"search":   `<circle cx="11" cy="11" r="7"/><path d="m20 20-4-4"/>`,
	"send":     `<path d="M22 2 11 13"/><path d="M22 2 15 22l-4-9-9-4z"/>`,
	"git":      `<circle cx="12" cy="6" r="2"/><circle cx="12" cy="18" r="2"/><path d="M12 8v8"/>`,
}

func icon(name string) template.HTML {
	paths, ok := icons[name]
	if !ok {
		paths = icons["info"]
	}
	return template.HTML(fmt.Sprintf(`<svg class="icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">%s</svg>`, paths))
}
