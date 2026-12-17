package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/profile"
	"github.com/cinc-project/cinc-collector/internal/storage"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// registerProfileRoutes wires the InSpec profile store: where profiles are
// published and where cinc-server-ng (for chef-client) and InSpec users
// download them. A profile is <namespace>/<name>, with versions; namespaces
// are created first (namespaces.go). Metadata lives in SereneDB; tarball
// bytes live in blob storage (local filesystem in dev, S3 in production) --
// see docs/specs for why the tarball itself isn't stored in SereneDB.
func (a *API) registerProfileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v0/profiles/{namespace}", a.require(auth.ProfilesWrite, a.handleUploadProfile))
	mux.HandleFunc("POST /api/v0/profiles", a.handleUploadWithoutNamespace)
	mux.HandleFunc("GET /api/v0/profiles", a.require(auth.ProfilesRead, a.handleListProfiles))
	mux.HandleFunc("GET /api/v0/profiles/{namespace}/{name}/tar", a.require(auth.ProfilesRead, a.handleDownloadLatestProfile))
	mux.HandleFunc("GET /api/v0/profiles/{namespace}/{name}/{version}/tar", a.require(auth.ProfilesRead, a.handleDownloadProfile))
	mux.HandleFunc("DELETE /api/v0/profiles/{namespace}/{name}/{version}", a.require(auth.ProfilesDelete, a.handleDeleteProfile))
}

// keyOrg returns the org a request works on, which is always the key's. A
// caller may name the org it expects with ?org=. A key scoped to any other
// org is then refused, rather than answered from its own org's data:
// cinc-server-ng passes the requesting node's org, so a server holding
// another org's key can't hand that org's profiles to the node. A key with
// no org (one minted before keys required one) can't use these routes.
func (a *API) keyOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	org := auth.TokenOrg(r.Context())
	if want := r.URL.Query().Get("org"); want != "" && want != org {
		writeError(w, http.StatusForbidden, "this key is not scoped to org "+want)
		return "", false
	}
	if org == "" && a.auth != nil {
		writeError(w, http.StatusForbidden, "this key belongs to no org; mint one with an org to use this route")
		return "", false
	}
	return org, true
}

// handleUploadWithoutNamespace answers the pre-namespace upload form,
// POST /api/v0/profiles?name=&version=, with where uploads go now.
func (a *API) handleUploadWithoutNamespace(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusBadRequest,
		"upload to POST /api/v0/profiles/{namespace}; the profile's name and version come from its inspec.yml")
}

// handleUploadProfile publishes a profile version into a namespace. The
// body is the profile as a .tar.gz (as `inspec archive` writes it); its
// name and version come from its inspec.yml. The key needs profiles:write
// on the namespace, which must exist. A version that already exists is
// refused with 409: publish a change as a new version.
func (a *API) handleUploadProfile(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	ns := r.PathValue("namespace")
	if !a.allows(r, auth.ProfilesWrite, ns) {
		writeError(w, http.StatusForbidden, "this key may not publish to namespace "+ns)
		return
	}
	if !a.namespaceExists(w, r, org, ns) {
		return
	}

	tmp, err := os.CreateTemp("", "cinc-collector-profile-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to buffer upload")
		return
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	defer func() { _ = tmp.Close() }()

	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, hasher), r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read upload body")
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to rewind upload buffer")
		return
	}
	info, err := profile.Read(tmp)
	if err != nil {
		if profile.IsInvalid(err) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to read the profile")
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to rewind upload buffer")
		return
	}

	// Claim the version before writing its tarball. The unique constraint on
	// (org, namespace, name, version) then decides between concurrent
	// uploads, and an upload of a version that already exists never reaches
	// the tarball the recorded SHA-256 describes.
	var uploadedBy string
	if p := auth.PrincipalFrom(r.Context()); p != nil {
		uploadedBy = p.ID
	}
	key := fmt.Sprintf("%s/%s/%s/%s.tar.gz", org, ns, info.Name, info.Version)
	meta, err := a.opts.Profiles.Create(r.Context(), store.ProfileMetadata{
		Org:            org,
		Namespace:      ns,
		Name:           info.Name,
		Version:        info.Version,
		Title:          info.Title,
		Summary:        info.Summary,
		Maintainer:     info.Maintainer,
		SHA256:         hex.EncodeToString(hasher.Sum(nil)),
		StorageKey:     key,
		SizeBytes:      size,
		Metadata:       info.Metadata,
		UploadedBy:     uploadedBy,
		UploadedByUser: actingUser(r),
	})
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, fmt.Sprintf("profile %s/%s version %s already exists; publish the change as a new version", ns, info.Name, info.Version))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to store profile metadata")
		return
	}

	if err := a.opts.Blobs.Put(r.Context(), key, tmp, size); err != nil {
		// Unregister the version, so it is neither listed nor refused as
		// taken when it's uploaded again. This must run even if the client
		// has gone away.
		if delErr := a.opts.Profiles.Delete(context.WithoutCancel(r.Context()), org, ns, info.Name, info.Version); delErr != nil {
			slog.Error("profiles: failed to unregister a version whose tarball write failed",
				"org", org, "namespace", ns, "name", info.Name, "version", info.Version, "error", delErr)
		}
		slog.Error("profiles: failed to store profile tarball", "key", key, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to store profile tarball")
		return
	}

	writeJSON(w, http.StatusCreated, meta)
}

// namespaceExists reports whether org has namespace ns, writing 404 (or a
// 500) if not.
func (a *API) namespaceExists(w http.ResponseWriter, r *http.Request, org, ns string) bool {
	if !auth.ValidNamespaceName(ns) {
		writeError(w, http.StatusNotFound, "namespace "+ns+" does not exist")
		return false
	}
	_, err := a.opts.Namespaces.Get(r.Context(), org, ns)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "namespace "+ns+" does not exist; an admin creates it before anything is published to it")
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to look up namespace")
		return false
	}
	return true
}

// handleListProfiles lists the org's profile versions, newest upload first,
// optionally only one namespace's (?namespace=) or one profile's (?name=).
func (a *API) handleListProfiles(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	profiles, err := a.opts.Profiles.List(r.Context(), org, store.ProfileFilter{Namespace: q.Get("namespace"), Name: q.Get("name")})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list profiles")
		return
	}
	writeList(w, profiles)
}

func (a *API) handleDownloadProfile(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	meta, err := a.opts.Profiles.Get(r.Context(), org, r.PathValue("namespace"), r.PathValue("name"), r.PathValue("version"))
	a.serveProfileTarball(w, r, meta, err)
}

// handleDownloadLatestProfile serves a profile's highest version, for
// callers that name no version (chef-client's chef-server fetcher, for
// one).
func (a *API) handleDownloadLatestProfile(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	meta, err := a.opts.Profiles.Latest(r.Context(), org, r.PathValue("namespace"), r.PathValue("name"))
	a.serveProfileTarball(w, r, meta, err)
}

// serveProfileTarball writes the tarball meta describes, given the result of
// looking meta up. X-Profile-Version names the version served, which a
// caller asking for the latest doesn't otherwise know.
func (a *API) serveProfileTarball(w http.ResponseWriter, r *http.Request, meta *store.ProfileMetadata, lookupErr error) {
	if errors.Is(lookupErr, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "profile not found")
		return
	}
	if lookupErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to look up profile")
		return
	}

	blob, err := a.opts.Blobs.Get(r.Context(), meta.StorageKey)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "profile tarball missing from blob storage")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read profile tarball")
		return
	}
	defer func() { _ = blob.Close() }()

	w.Header().Set("Content-Type", "application/x-gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.tar.gz"`, meta.Name, meta.Version))
	w.Header().Set("X-Profile-Version", meta.Version)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, blob)
}

// handleDeleteProfile deletes one profile version. The key needs
// profiles:delete on its namespace.
func (a *API) handleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	ns, name, version := r.PathValue("namespace"), r.PathValue("name"), r.PathValue("version")
	if !a.allows(r, auth.ProfilesDelete, ns) {
		writeError(w, http.StatusForbidden, "this key may not delete profiles in namespace "+ns)
		return
	}

	meta, err := a.opts.Profiles.Get(r.Context(), org, ns, name, version)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "profile not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to look up profile")
		return
	}

	if err := a.opts.Profiles.Delete(r.Context(), org, ns, name, version); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete profile metadata")
		return
	}
	if err := a.opts.Blobs.Delete(r.Context(), meta.StorageKey); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete profile tarball")
		return
	}

	writeJSON(w, http.StatusOK, struct{}{})
}
