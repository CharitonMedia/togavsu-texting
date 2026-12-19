package texting

import (
	"html/template"
	"net/http"
	"sync"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// Screen layouts (core PRD 8.6). Each staff screen below is a layout page in the
// manifest (layout_pages); the core keeps each person's arrangement of it and their
// saved setups, and the screen draws its panels in that order with the setup bar and
// Customize buttons (pages/layout.html "grid"). Anyone who can open a screen can arrange
// it. A layout never changes what a person may see: every panel still reads the core as
// the viewer. Agents read and write the same arrangements through Texting's
// /m/texting/api/layouts/{page} endpoints (layoutapi.go) or the core's
// /api/v1/me/layout?page=m.texting.<page>. The manifest declares layouts:read and
// layouts:write; the core needs both to answer the arrangement.
//
// A panel the person hid has no side effect they can't see: the conversation screen marks
// the conversation read only when its Texts panel is shown.
//
// When the core can't answer (an older core, a lost connection), the screen draws its
// panels in the manifest's order with no setup bar.

// Layout page ids, as package/togavsu-module.yaml declares them.
const (
	pageInbox   = "inbox"
	pageThread  = "thread"
	pageMatter  = "matter"
	pageContact = "contact"
	pageAdmin   = "admin"
	pageAssign  = "assign"
)

// layoutAction is the frame address the layout forms post to; the route is
// POST /layout/{action}.
const layoutAction = Prefix + "/layout"

func (s *Server) layoutClient() modulekit.LayoutClient {
	return modulekit.LayoutClient{Core: s.c.Core, Token: s.c.Token, Module: ID, HTTP: s.c.HTTP}
}

// layoutForms takes the setup bar's and Customize buttons' forms; the core checks the
// context token they carry.
func (s *Server) layoutForms(w http.ResponseWriter, r *http.Request) {
	modulekit.LayoutFormHandler(s.layoutClient()).ServeHTTP(w, r)
}

// screen is one screen's panels as the viewer arranged them.
type screen struct {
	Page string
	v    modulekit.LayoutView
	live bool
}

// screen reads the viewer's arrangement of page. skip names panels this request has
// nothing to draw in (a list with no rows, a step that doesn't apply); they leave the
// view, so the Customize buttons move past only panels the person can see.
func (s *Server) screen(r *http.Request, v viewer, page string, skip ...string) screen {
	lv, err := modulekit.LayoutViewFor(r, s.layoutClient(), page, layoutAction)
	live := err == nil
	if !live {
		lv = modulekit.LayoutView{Page: page, Arrangement: declaredArrangement(page)}
	}
	if lv.CSRF == "" {
		// The kit copies the frame's session CSRF header; a page drawn in answer to a
		// form post carries the form's csrf field instead (viewer).
		lv.CSRF = v.SessionCSRF
	}
	if len(skip) > zero {
		drop := map[string]bool{}
		for _, id := range skip {
			drop[id] = true
		}
		var keep []modulekit.LayoutPanel
		for _, p := range lv.Arrangement.Panels {
			if !drop[p.ID] {
				keep = append(keep, p)
			}
		}
		lv.Arrangement.Panels = keep
	}
	return screen{Page: page, v: lv, live: live}
}

// Shows reports whether the viewer's arrangement shows panel.
func (sc screen) Shows(panel string) bool { return sc.v.Visible(panel) }

// Bar is the setup bar, or nothing when the core couldn't answer.
func (sc screen) Bar() template.HTML {
	if !sc.live {
		return ""
	}
	return sc.v.Bar()
}

// HasSide reports a shown panel in the side column.
func (sc screen) HasSide() bool { return len(sc.v.Column("", true)) > zero }

// Sides lists the columns to draw: main, and side when it has a shown panel.
func (sc screen) Sides() []bool {
	if sc.HasSide() {
		return []bool{false, true}
	}
	return []bool{false}
}

// Column lists a column's shown panels in the viewer's order.
func (sc screen) Column(side bool) []modulekit.LayoutPanel { return sc.v.Column("", side) }

// Buttons are a panel's Customize buttons.
func (sc screen) Buttons(id string) template.HTML {
	if !sc.live {
		return ""
	}
	return sc.v.Buttons(id)
}

// HiddenPanels is the Customize list of hidden panels.
func (sc screen) HiddenPanels() template.HTML {
	if !sc.live {
		return ""
	}
	return sc.v.HiddenPanels("")
}

var (
	declaredOnce  sync.Once
	declaredPages map[string]modulekit.LayoutPage
)

// declaredPage reports whether the manifest declares page under layout_pages.
func declaredPage(page string) bool {
	declaredArrangement(page)
	_, ok := declaredPages[page]
	return ok
}

// declaredArrangement is page's panels as the manifest declares them: the standard
// layout, with no saved setups.
func declaredArrangement(page string) modulekit.LayoutArrangement {
	declaredOnce.Do(func() {
		declaredPages = map[string]modulekit.LayoutPage{}
		raw, err := packageFS.ReadFile("package/togavsu-module.yaml")
		if err != nil {
			return
		}
		m, err := modulekit.ParseManifest(raw)
		if err != nil {
			return
		}
		for _, p := range m.LayoutPages {
			declaredPages[p.ID] = p
		}
	})
	p := declaredPages[page]
	a := modulekit.LayoutArrangement{Page: modulekit.LayoutPageID(ID, page), Title: p.Title}
	for _, side := range []bool{false, true} {
		order := zero
		for _, d := range p.Panels {
			if d.Side != side {
				continue
			}
			col := "main"
			if side {
				col = "side"
			}
			a.Panels = append(a.Panels, modulekit.LayoutPanel{ID: d.ID, Title: d.Title, Tab: d.Tab, Column: col, Side: side, Hidden: d.Hidden, Order: order})
			order++
		}
	}
	return a
}
