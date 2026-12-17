package api

import (
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// registerKeyRoutes wires API key administration (keys:admin) for the
// caller's own org, and whoami for any key.
func (a *API) registerKeyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v0/whoami", a.require("", a.handleWhoami))
	mux.HandleFunc("GET /api/v0/keys", a.require(auth.KeysAdmin, a.handleListKeys))
	mux.HandleFunc("POST /api/v0/keys", a.require(auth.KeysAdmin, a.handleCreateKey))
	mux.HandleFunc("DELETE /api/v0/keys/{id}", a.require(auth.KeysAdmin, a.handleRevokeKey))
}

// whoami is GET /api/v0/whoami's answer: the calling key, without secrets.
type whoami struct {
	ID          string
	Name        string
	Org         string
	Permissions auth.Grants
	ExpiresAt   *time.Time
}

func (a *API) handleWhoami(w http.ResponseWriter, r *http.Request) {
	p := auth.PrincipalFrom(r.Context())
	if p == nil {
		writeError(w, http.StatusUnauthorized, "no key")
		return
	}
	grants := p.Grants
	if grants == nil {
		grants = auth.Grants{}
	}
	writeJSON(w, http.StatusOK, whoami{ID: p.ID, Name: p.Name, Org: p.Org, Permissions: grants, ExpiresAt: p.ExpiresAt})
}

func (a *API) handleListKeys(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	keys, err := a.opts.Tokens.List(r.Context(), org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list keys")
		return
	}
	writeList(w, keys)
}

// createKeyRequest is POST /api/v0/keys's body. Exactly one of Preset and
// Permissions is given; Namespaces goes with the publisher preset.
type createKeyRequest struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Preset      string      `json:"preset"`
	Namespaces  []string    `json:"namespaces"`
	Permissions auth.Grants `json:"permissions"`
	ExpiresAt   *time.Time  `json:"expires_at"`
}

// createdKey is POST /api/v0/keys's answer: the stored key, plus its
// plaintext value, shown this once.
type createdKey struct {
	store.TokenInfo
	Key string
}

var keyName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,99}$`)

func (a *API) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	var req createKeyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !keyName.MatchString(req.Name) {
		writeError(w, http.StatusBadRequest, "invalid key name: use 1 to 100 letters, digits, '_', '.', '@' or '-'")
		return
	}
	if len(req.Description) > 500 {
		writeError(w, http.StatusBadRequest, "description is longer than 500 characters")
		return
	}
	grants, err := requestedGrants(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A keys:admin key administers its own org; a permission reaching past
	// it (reports:write-any-org) is the CLI's alone to grant.
	for _, gr := range grants {
		if gr.Permission.CLIOnly() {
			writeError(w, http.StatusForbidden, string(gr.Permission)+" can only be granted with the cinc-collector CLI")
			return
		}
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(a.opts.Now()) {
		writeError(w, http.StatusBadRequest, "expires_at must be in the future")
		return
	}
	// Every namespace a grant names must exist, so a key can't be readied
	// for a namespace nobody has created (and claimed) yet.
	for _, gr := range grants {
		for _, ns := range gr.Namespaces {
			if ns == auth.AllNamespaces {
				continue
			}
			if _, err := a.opts.Namespaces.Get(r.Context(), org, ns); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, http.StatusBadRequest, "namespace "+ns+" does not exist")
				} else {
					writeError(w, http.StatusInternalServerError, "failed to look up namespace")
				}
				return
			}
		}
	}

	plaintext, info, err := a.opts.Tokens.Create(r.Context(), store.TokenSpec{
		Name: req.Name, Org: org, Grants: grants, ExpiresAt: req.ExpiresAt,
		Description: req.Description, CreatedBy: createdBy(r),
	})
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "a key named "+req.Name+" already exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create key")
		return
	}
	writeJSON(w, http.StatusCreated, createdKey{TokenInfo: info, Key: plaintext})
}

// requestedGrants resolves a create request's preset or explicit
// permissions to validated grants.
func requestedGrants(req createKeyRequest) (auth.Grants, error) {
	switch {
	case req.Preset != "" && len(req.Permissions) > 0:
		return nil, errors.New("give a preset or permissions, not both")
	case req.Preset != "":
		return auth.Preset(req.Preset, req.Namespaces)
	case len(req.Namespaces) > 0:
		return nil, errors.New("namespaces goes with the publisher preset; put an explicit permission's namespaces inside it")
	}
	g := req.Permissions.Normalize()
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return g, nil
}

func (a *API) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	err := a.opts.Tokens.RevokeID(r.Context(), org, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to revoke key")
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}
