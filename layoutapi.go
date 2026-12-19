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
// Each has an operationId, takes the context token in its header and lists its body, so
// the core lists it as a module tool for agents.
func (s *Server) layoutRoutes() []route {
	str := map[string]any{"type": "string"}
	body := func(props map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": props}
	}
	empty := body(map[string]any{})
	named := body(map[string]any{"name": str})
	return []route{
		{Method: "GET", Path: "/api/layouts/{page}", Summary: "Read the viewer's arrangement of a Texting screen (page: inbox, thread, matter, contact, admin or assign)", OpID: "layoutRead", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/panels/{panel}/{op}", Summary: "Change one panel of a screen (op: hide, show, up, down, side or main; past, the shown panel it moves past)", OpID: "layoutPanel", Body: body(map[string]any{"past": str}), h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups", Summary: "Save the viewer's arrangement of a screen as a setup (name, default)", OpID: "layoutSaveSetup", Body: body(map[string]any{"name": str, "default": map[string]any{"type": "boolean"}}), h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/apply", Summary: "Open a saved setup of a screen", OpID: "layoutApplySetup", Body: empty, h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/default", Summary: "Make a saved setup the viewer's default for a screen and open it", OpID: "layoutDefaultSetup", Body: empty, h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/rename", Summary: "Rename a saved setup of a screen (name)", OpID: "layoutRenameSetup", Body: named, h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/setups/{setup_id}/overwrite", Summary: "Replace a saved setup with the viewer's arrangement of a screen", OpID: "layoutOverwriteSetup", Body: empty, h: s.apiLayout},
		{Method: "DELETE", Path: "/api/layouts/{page}/setups/{setup_id}", Summary: "Delete a saved setup of a screen", OpID: "layoutDeleteSetup", h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/reset", Summary: "Open a Reset choice of a screen (setup_id; empty opens the viewer's default, else the standard layout)", OpID: "layoutReset", Body: body(map[string]any{"setup_id": str}), h: s.apiLayout},
		{Method: "POST", Path: "/api/layouts/{page}/role-layout", Summary: "Make the viewer's arrangement of a screen the starting layout for a role (role). Togavsu decides who may", OpID: "layoutRoleLayout", Body: body(map[string]any{"role": str}), h: s.apiLayout},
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
	if page == pageAdmin && !v.IsAdmin() {
		s.fail(w, r, forbidden("Only a firm admin can do this."))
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
	// A copy of the configured client keeps its timeout, redirect policy and cookie jar;
	// only its transport is wrapped.
	hc := http.Client{}
	if s.c.HTTP != nil {
		hc = *s.c.HTTP
	}
	hc.Transport = keepBody{base: s.c.HTTP, into: &raw, key: r.Header.Get("Idempotency-Key")}
	lc.HTTP = &hc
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
	case "conflict":
		// A setup of that name is already saved.
		return conflict("conflict", msg)
	case "idempotency_conflict":
		return conflict("idempotency_conflict", msg)
	case "scope_denied":
		return &inputError{Status: http.StatusForbidden, Code: "scope_denied", Msg: msg}
	case "unauthenticated", "unauthorized":
		return &inputError{Status: http.StatusUnauthorized, Code: "unauthorized", Msg: "Open Texting from Togavsu so it knows who you are."}
	case "", "core_unavailable":
		return coreUnavailable()
	}
	return &inputError{Status: http.StatusBadGateway, Code: modulekit.Code(err), Msg: msg}
}

// keepBody keeps a copy of the core's answer, so the endpoint can pass it on as sent,
// and passes the caller's Idempotency-Key on to the core, so a retried change is made
// once.
type keepBody struct {
	base *http.Client
	into *bytes.Buffer
	key  string
}

func (k keepBody) RoundTrip(req *http.Request) (*http.Response, error) {
	rt := http.DefaultTransport
	if k.base != nil && k.base.Transport != nil {
		rt = k.base.Transport
	}
	if k.key != "" && req.Method != http.MethodGet {
		req = req.Clone(req.Context())
		req.Header.Set("Idempotency-Key", k.key)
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
