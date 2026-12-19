package texting

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// Agent endpoints for the screen layouts (layouts.go). Each one does what a setup bar or
// Customize button does on a Texting screen, as the person the context token names, and
// answers the core's JSON as the core sent it: the arrangement after the change, or
// {"acknowledged": true}. Only the pages the manifest declares are accepted.

// layoutRoutes are the layout endpoints, in the route table so openapi.json lists them.
func (s *Server) layoutRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/layouts/{page}", Summary: "Read the viewer's arrangement of a Texting screen (page: inbox, thread, matter, contact, admin or assign)", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/panels/{panel}/{op}", Summary: "Change one panel of a screen (op: hide, show, up, down, side or main; past, the shown panel it moves past)", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups", Summary: "Save the viewer's arrangement of a screen as a setup (name, default)", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/apply", Summary: "Open a saved setup of a screen", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/default", Summary: "Make a saved setup the viewer's default for a screen and open it", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/rename", Summary: "Rename a saved setup of a screen (name)", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/overwrite", Summary: "Replace a saved setup with the viewer's arrangement of a screen", h: s.apiLayout},
		{Method: "DELETE", Path: "/api/layouts/{page}/setups/{setup_id}", Summary: "Delete a saved setup of a screen", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/reset", Summary: "Open a Reset choice of a screen (setup_id; empty opens the viewer's default, else the standard layout)", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/role-layout", Summary: "Make the viewer's arrangement of a screen the starting layout for a role (role). Togavsu decides who may", h: s.apiLayout},
	}
}

var layoutOps = map[string]bool{modulekit.PanelHide: true, modulekit.PanelShow: true, modulekit.PanelUp: true,
	modulekit.PanelDown: true, modulekit.PanelSide: true, modulekit.PanelMain: true}

// apiLayout serves every layout endpoint: the route names the call.
func (s *Server) apiLayout(w http.ResponseWriter, r *http.Request, v viewer) {
	page := r.PathValue("page")
	if !declaredPage(page) {
		s.fail(w, r, notFound())
		return
	}
	if s.c.Core == "" || s.c.Token == "" {
		s.fail(w, r, &inputError{Status: http.StatusServiceUnavailable, Code: "core_unavailable", Msg: "Togavsu didn't answer. Try again in a minute."})
		return
	}
	var in struct {
		Past    string `json:"past"`
		Name    string `json:"name"`
		Default bool   `json:"default"`
		SetupID string `json:"setup_id"`
		Role    string `json:"role"`
	}
	if r.Method == http.MethodPost {
		if err := s.readInput(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	var raw bytes.Buffer
	lc := s.layoutClient()
	lc.HTTP = &http.Client{Transport: keepBody{base: s.c.HTTP, into: &raw}}
	ctx, tok, setup := r.Context(), v.Token, modulekit.ID(r.PathValue("setup_id"))
	var err error
	switch r.Pattern {
	case "GET /api/layouts/{page}":
		_, err = lc.Arrangement(ctx, tok, page)
	case "POST /api/layouts/{page}/panels/{panel}/{op}":
		op := r.PathValue("op")
		if !layoutOps[op] {
			s.fail(w, r, unprocessable("The change must be hide, show, up, down, side or main."))
			return
		}
		_, err = lc.PanelOp(ctx, tok, page, r.PathValue("panel"), op, in.Past)
	case "POST /api/layouts/{page}/setups":
		_, err = lc.SaveSetup(ctx, tok, page, in.Name, in.Default)
	case "POST /api/layouts/{page}/setups/{setup_id}/apply":
		_, err = lc.ApplySetup(ctx, tok, page, setup)
	case "POST /api/layouts/{page}/setups/{setup_id}/default":
		_, err = lc.DefaultSetup(ctx, tok, page, setup)
	case "POST /api/layouts/{page}/setups/{setup_id}/rename":
		_, err = lc.RenameSetup(ctx, tok, page, in.Name, setup)
	case "POST /api/layouts/{page}/setups/{setup_id}/overwrite":
		_, err = lc.OverwriteSetup(ctx, tok, page, setup)
	case "DELETE /api/layouts/{page}/setups/{setup_id}":
		_, err = lc.DeleteSetup(ctx, tok, page, setup)
	case "POST /api/layouts/{page}/reset":
		_, err = lc.Reset(ctx, tok, page, modulekit.ID(in.SetupID))
	case "POST /api/layouts/{page}/role-layout":
		_, err = lc.SetRoleLayout(ctx, tok, page, in.Role)
	default:
		s.fail(w, r, notFound())
		return
	}
	if err != nil {
		s.fail(w, r, layoutError(err, raw.Bytes()))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw.Bytes())
}

// layoutError is a refused layout call in Texting's error shape, with the message in the
// core's answer, which is written for the person.
func layoutError(err error, answer []byte) error {
	msg := "Togavsu couldn't change the layout. Try again in a minute."
	var problem struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(answer, &problem) == nil && strings.TrimSpace(problem.Message) != "" {
		msg = problem.Message
	}
	switch modulekit.Code(err) {
	case "validation", "validation_failed":
		return unprocessable(msg)
	case "forbidden":
		return forbidden(msg)
	case "not_found":
		return &inputError{Status: http.StatusNotFound, Code: "not_found", Msg: msg}
	case "layout_limit":
		return conflict("layout_limit", msg)
	case "unauthenticated", "unauthorized":
		return &inputError{Status: http.StatusUnauthorized, Code: "unauthorized", Msg: "Open Texting from Togavsu so it knows who you are."}
	case "":
		return &inputError{Status: http.StatusServiceUnavailable, Code: "core_unavailable", Msg: "Togavsu didn't answer. Try again in a minute."}
	}
	return &inputError{Status: http.StatusBadGateway, Code: modulekit.Code(err), Msg: msg}
}

// keepBody keeps a copy of the core's answer, so the endpoint can pass it on as sent.
type keepBody struct {
	base *http.Client
	into *bytes.Buffer
}

func (k keepBody) RoundTrip(req *http.Request) (*http.Response, error) {
	rt := http.DefaultTransport
	if k.base != nil && k.base.Transport != nil {
		rt = k.base.Transport
	}
	res, err := rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(res.Body, k.into), res.Body}
	return res, nil
}
