package web

import (
	"context"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/web/components/icon"
)

// section is the navigation entry a page belongs to, which the nav highlights.
type section int

const (
	sectionNone section = iota
	sectionDownloads
	sectionLibrary
	sectionUpcoming
	sectionSettings
	sectionLog
)

// page is what the layout needs to know about the page it wraps.
type page struct {
	// Title is the page's heading, and the document title before " · Stagehand".
	Title   string
	Section section
	// Expect is the id of an element the page's head asks the browser to wait for before it
	// first paints, for a page that scrolls itself as it loads. Empty asks for nothing.
	Expect string
}

type navEntry struct {
	section section
	label   string
	path    string
	icon    func(...icon.Props) templ.Component
}

var (
	navDownloads = navEntry{sectionDownloads, "Downloads", "/", icon.Download}
	navLibrary   = navEntry{sectionLibrary, "Library", "/library", icon.LibraryBig}
	navUpcoming  = navEntry{sectionUpcoming, "Upcoming", "/upcoming", icon.CalendarDays}
	navSettings  = navEntry{sectionSettings, "Settings", "/settings", icon.Settings}
	navLog       = navEntry{sectionLog, "Log", "/log", icon.ScrollText}

	// Primary entries sit on the left of the desktop bar and get their own phone tabs.
	// Secondary ones sit on the right on desktop and fold into More on phones.
	navPrimary   = []navEntry{navDownloads, navLibrary, navUpcoming}
	navSecondary = []navEntry{navSettings, navLog}
)

// secondaryNav returns the secondary nav entries visible in ctx, omitting Settings when web
// settings are disabled.
func secondaryNav(ctx context.Context) []navEntry {
	if settingsEnabled(ctx) {
		return navSecondary
	}
	return []navEntry{navLog}
}

// inSecondary says whether s is one of the entries behind More on phones, so More can show as
// active when one of them is.
func inSecondary(ctx context.Context, s section) bool {
	for _, e := range secondaryNav(ctx) {
		if e.section == s {
			return true
		}
	}
	return false
}
