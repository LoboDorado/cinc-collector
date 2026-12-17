package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// registerNamespaceRoutes wires profile owner namespaces: an admin creates
// one before anything can be published to it, and keys' profiles:write and
// profiles:delete grants name the namespaces they cover.
func (a *API) registerNamespaceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v0/namespaces", a.require(auth.ProfilesRead, a.handleListNamespaces))
	mux.HandleFunc("POST /api/v0/namespaces", a.require(auth.NamespacesAdmin, a.handleCreateNamespace))
	mux.HandleFunc("DELETE /api/v0/namespaces/{name}", a.require(auth.NamespacesAdmin, a.handleDeleteNamespace))
}

func (a *API) handleListNamespaces(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	list, err := a.opts.Namespaces.List(r.Context(), org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list namespaces")
		return
	}
	writeList(w, list)
}

// createNamespaceRequest is POST /api/v0/namespaces's body.
type createNamespaceRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (a *API) handleCreateNamespace(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	var req createNamespaceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !auth.ValidNamespaceName(req.Name) {
		writeError(w, http.StatusBadRequest, "invalid namespace name: use 1 to 63 lowercase letters, digits, '_', '.' or '-', starting with a letter or digit")
		return
	}
	if len(req.Description) > 500 {
		writeError(w, http.StatusBadRequest, "description is longer than 500 characters")
		return
	}
	n, err := a.opts.Namespaces.Create(r.Context(), store.Namespace{
		Org: org, Name: req.Name, Description: req.Description, CreatedBy: createdBy(r),
	})
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "namespace "+req.Name+" already exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create namespace")
		return
	}
	writeJSON(w, http.StatusCreated, n)
}

func (a *API) handleDeleteNamespace(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	err := a.opts.Namespaces.Delete(r.Context(), org, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "namespace "+name+" does not exist")
	case errors.Is(err, store.ErrNotEmpty):
		writeError(w, http.StatusConflict, "namespace "+name+" still holds profiles; delete them first")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to delete namespace")
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// decodeJSON decodes r's body into v, refusing unknown fields, and writes a
// 400 if that fails.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}
