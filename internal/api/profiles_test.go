package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/storage"
	"github.com/cinc-project/cinc-collector/internal/storage/local"
	"github.com/cinc-project/cinc-collector/internal/store"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// An upload takes its name and version from the tarball's inspec.yml and
// lands in the namespace in its path.
func TestProfileUploadReadsInspecYML(t *testing.T) {
	e := newTestEnv(t, nil)
	e.namespace("security")
	tarball := profileTarball(t, "cis-rhel9", "1.2.0", "")

	code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/security", tarball)
	if code != http.StatusCreated {
		t.Fatalf("upload = %d %s, want 201", code, body)
	}
	var got store.ProfileMetadata
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Namespace != "security" || got.Name != "cis-rhel9" || got.Version != "1.2.0" || got.Title != "cis-rhel9 title" || got.SHA256 != sha256Hex(tarball) {
		t.Errorf("upload answered %+v", got)
	}
	if strings.Contains(string(body), "StorageKey") {
		t.Errorf("the answer exposes the storage key: %s", body)
	}

	code, dl, hdr := e.do(e.admin, "GET", "/api/v0/profiles/security/cis-rhel9/1.2.0/tar", nil)
	if code != http.StatusOK || !bytes.Equal(dl, tarball) {
		t.Fatalf("download = %d, %d bytes; want 200 with the uploaded tarball", code, len(dl))
	}
	if hdr.Get("X-Profile-Version") != "1.2.0" {
		t.Errorf("X-Profile-Version = %q", hdr.Get("X-Profile-Version"))
	}

	for _, tc := range []struct {
		what, path string
		body       []byte
		want       int
		text       string
	}{
		{"not a tarball", "/api/v0/profiles/security", []byte("not gzip"), http.StatusBadRequest, "not a gzip"},
		{"unknown namespace", "/api/v0/profiles/nope", tarball, http.StatusNotFound, "does not exist"},
		{"old upload form", "/api/v0/profiles?name=x&version=1", tarball, http.StatusBadRequest, "/api/v0/profiles/{namespace}"},
		// macOS tar's AppleDouble files break the scan on every node, so the
		// upload is refused, with how to build the tarball instead.
		{"macOS metadata", "/api/v0/profiles/security", macOSTarball(t), http.StatusBadRequest, "COPYFILE_DISABLE=1"},
	} {
		code, body, _ := e.do(e.admin, "POST", tc.path, tc.body)
		if code != tc.want || !strings.Contains(errorText(body), tc.text) {
			t.Errorf("%s: %d %s, want %d mentioning %q", tc.what, code, body, tc.want, tc.text)
		}
	}
}

// Uploading a version that already exists must be refused with 409 and must
// leave the stored tarball alone. The first version of the handler wrote the
// tarball over the old one before discovering the version was taken, then
// answered 500, leaving bytes that no longer matched the recorded SHA-256.
func TestProfileUploadOfAnExistingVersionIsRefusedAndKeepsTheTarball(t *testing.T) {
	e := newTestEnv(t, nil)
	e.namespace("security")
	first, second := profileTarball(t, "baseline", "1.0.0", "first"), profileTarball(t, "baseline", "1.0.0", "second")

	if code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/security", first); code != http.StatusCreated {
		t.Fatalf("first upload = %d %s, want 201", code, body)
	}
	if code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/security", second); code != http.StatusConflict {
		t.Fatalf("second upload of the same version = %d %s, want 409", code, body)
	}
	code, got, _ := e.do(e.admin, "GET", "/api/v0/profiles/security/baseline/1.0.0/tar", nil)
	if code != http.StatusOK || !bytes.Equal(got, first) {
		t.Errorf("download after a refused re-upload = %d, want the first upload's bytes", code)
	}
	_, listBody, _ := e.do(e.admin, "GET", "/api/v0/profiles", nil)
	var list []store.ProfileMetadata
	if err := json.Unmarshal(listBody, &list); err != nil {
		t.Fatalf("decode list: %v (%s)", err, listBody)
	}
	if len(list) != 1 || list[0].SHA256 != sha256Hex(first) {
		t.Errorf("list = %+v, want one entry with the first upload's SHA-256", list)
	}
}

// Without a version, a download gets the highest one: chef-client's
// chef-server fetcher may ask for a profile that way.
func TestProfileDownloadOfTheLatestVersion(t *testing.T) {
	e := newTestEnv(t, nil)
	e.namespace("security")
	e.namespace("app")
	for _, v := range []string{"1.9.0", "1.10.0", "1.2.0"} {
		if code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/security", profileTarball(t, "baseline", v, v)); code != http.StatusCreated {
			t.Fatalf("upload %s = %d %s", v, code, body)
		}
	}
	// A higher version in another namespace is another profile.
	if code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/app", profileTarball(t, "baseline", "9.0.0", "app")); code != http.StatusCreated {
		t.Fatalf("upload to app = %d %s", code, body)
	}

	code, got, hdr := e.do(e.admin, "GET", "/api/v0/profiles/security/baseline/tar", nil)
	if code != http.StatusOK || !bytes.Equal(got, profileTarball(t, "baseline", "1.10.0", "1.10.0")) || hdr.Get("X-Profile-Version") != "1.10.0" {
		t.Errorf("latest download = %d, version %q; want 1.10.0's tarball", code, hdr.Get("X-Profile-Version"))
	}
	if code, body, _ := e.do(e.admin, "GET", "/api/v0/profiles/security/missing/tar", nil); code != http.StatusNotFound {
		t.Errorf("latest of an unknown profile = %d %s, want 404", code, body)
	}

	// The list filters by namespace and by name.
	_, listBody, _ := e.do(e.admin, "GET", "/api/v0/profiles?namespace=app", nil)
	var list []store.ProfileMetadata
	if err := json.Unmarshal(listBody, &list); err != nil || len(list) != 1 || list[0].Version != "9.0.0" {
		t.Errorf("list ?namespace=app = %s, want only app's version", listBody)
	}
}

// profiles:write and profiles:delete are per namespace: a publisher for one
// namespace can't touch another's profiles, and a read-only key can't
// publish at all.
func TestProfileWritesAreScopedToNamespaces(t *testing.T) {
	e := newTestEnv(t, nil)
	e.namespace("security")
	e.namespace("app")
	publisher := e.mint("publisher", mustPreset(t, "publisher", []string{"security"}), nil)
	reader := e.mint("reader", mustPreset(t, "read-only", nil), nil)

	// Baseline: the publisher can publish and delete in its own namespace.
	if code, body, _ := e.do(publisher, "POST", "/api/v0/profiles/security", profileTarball(t, "p", "1.0.0", "")); code != http.StatusCreated {
		t.Fatalf("publisher upload to its namespace = %d %s, want 201", code, body)
	}
	if code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/app", profileTarball(t, "p", "1.0.0", "")); code != http.StatusCreated {
		t.Fatalf("admin upload to app = %d %s", code, body)
	}

	for _, tc := range []struct {
		who, token, method, path string
	}{
		{"publisher", publisher, "POST", "/api/v0/profiles/app"},
		{"publisher", publisher, "DELETE", "/api/v0/profiles/app/p/1.0.0"},
		{"reader", reader, "POST", "/api/v0/profiles/security"},
		{"reader", reader, "DELETE", "/api/v0/profiles/security/p/1.0.0"},
	} {
		code, body, _ := e.do(tc.token, tc.method, tc.path, profileTarball(t, "p", "2.0.0", ""))
		if code != http.StatusForbidden {
			t.Errorf("%s %s %s = %d %s, want 403", tc.who, tc.method, tc.path, code, body)
		}
	}
	// Reading is org-wide.
	if code, _, _ := e.do(reader, "GET", "/api/v0/profiles/app/p/1.0.0/tar", nil); code != http.StatusOK {
		t.Errorf("reader download = %d, want 200", code)
	}
	if code, body, _ := e.do(publisher, "DELETE", "/api/v0/profiles/security/p/1.0.0", nil); code != http.StatusOK {
		t.Errorf("publisher delete in its namespace = %d %s, want 200", code, body)
	}
	if code, _, _ := e.do(e.admin, "GET", "/api/v0/profiles/app/p/1.0.0/tar", nil); code != http.StatusOK {
		t.Errorf("a refused delete removed app's profile")
	}
}

// Every profile route is scoped to the key's org. A caller may name the org
// it expects with ?org=, and a key scoped to any other org is refused
// rather than answered from its own org's library: cinc-server-ng passes
// the requesting node's org, so a server whose key belongs to another org
// gets a clear 403 instead of serving that org's profiles to the node.
func TestProfileRoutesRefuseAnOrgOtherThanTheKeys(t *testing.T) {
	e := newTestEnv(t, nil)
	e.namespace("security")
	if code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/security", profileTarball(t, "baseline", "1.0.0", "")); code != http.StatusCreated {
		t.Fatalf("upload = %d %s", code, body)
	}
	for _, path := range []string{
		"/api/v0/profiles/security/baseline/1.0.0/tar?org=" + e.org,
		"/api/v0/profiles/security/baseline/tar?org=" + e.org,
		"/api/v0/profiles?org=" + e.org,
	} {
		if code, body, _ := e.do(e.admin, "GET", path, nil); code != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", path, code, body)
		}
	}
	for _, rt := range []struct{ method, path string }{
		{"GET", "/api/v0/profiles/security/baseline/1.0.0/tar?org=someone-else"},
		{"GET", "/api/v0/profiles/security/baseline/tar?org=someone-else"},
		{"GET", "/api/v0/profiles?org=someone-else"},
		{"POST", "/api/v0/profiles/security?org=someone-else"},
		{"DELETE", "/api/v0/profiles/security/baseline/1.0.0?org=someone-else"},
		{"GET", "/api/v0/namespaces?org=someone-else"},
		{"GET", "/api/v0/keys?org=someone-else"},
	} {
		if code, body, _ := e.do(e.admin, rt.method, rt.path, []byte("x")); code != http.StatusForbidden {
			t.Errorf("%s %s = %d %s, want 403", rt.method, rt.path, code, body)
		}
	}
	if code, _, _ := e.do(e.admin, "GET", "/api/v0/profiles/security/baseline/1.0.0/tar", nil); code != http.StatusOK {
		t.Errorf("the refused DELETE removed the profile")
	}
}

// failingPut is a blob store whose writes always fail.
type failingPut struct{ storage.Backend }

func (failingPut) Put(context.Context, string, io.Reader, int64) error {
	return errors.New("blob store unavailable")
}

// When the tarball can't be written, the version must not stay registered:
// otherwise it would be listed, and also refused as already taken when
// uploaded again.
func TestProfileUploadLeavesNothingRegisteredWhenTheTarballWriteFails(t *testing.T) {
	lb, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := newTestEnv(t, failingPut{lb})
	e.namespace("security")

	code, body, _ := e.do(e.admin, "POST", "/api/v0/profiles/security", profileTarball(t, "baseline", "1.0.0", ""))
	if code != http.StatusInternalServerError {
		t.Fatalf("upload with a failing blob store = %d %s, want 500", code, body)
	}
	if _, err := e.profiles.Get(context.Background(), e.org, "security", "baseline", "1.0.0"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("profile metadata after a failed tarball write: Get = %v, want ErrNotFound", err)
	}
}

// Every route needs its permission: a key without it is refused with 403
// before the handler runs, and a key with it gets past that check.
func TestEveryRouteNeedsItsPermission(t *testing.T) {
	e := newTestEnv(t, nil)
	e.namespace("security")
	routes := []struct {
		method, path string
		perm         auth.Permission
		body         string
	}{
		{"POST", "/data-collector/v0", auth.ReportsWrite, `{"message_type":"run_start"}`},
		{"GET", "/api/v0/nodes", auth.ReportsRead, ""},
		{"GET", "/api/v0/nodes/x/runs", auth.ReportsRead, ""},
		{"GET", "/api/v0/compliance/search?q=x", auth.ReportsRead, ""},
		{"GET", "/api/v0/profiles", auth.ProfilesRead, ""},
		{"GET", "/api/v0/namespaces", auth.ProfilesRead, ""},
		{"GET", "/api/v0/profiles/security/x/tar", auth.ProfilesRead, ""},
		{"POST", "/api/v0/profiles/security", auth.ProfilesWrite, ""},
		{"DELETE", "/api/v0/profiles/security/x/1.0.0", auth.ProfilesDelete, ""},
		{"POST", "/api/v0/namespaces", auth.NamespacesAdmin, `{"name":"made-by-test"}`},
		{"DELETE", "/api/v0/namespaces/nope", auth.NamespacesAdmin, ""},
		{"GET", "/api/v0/keys", auth.KeysAdmin, ""},
		{"POST", "/api/v0/keys", auth.KeysAdmin, `{"name":"x","preset":"ingest"}`},
		{"DELETE", "/api/v0/keys/00000000-0000-0000-0000-000000000000", auth.KeysAdmin, ""},
	}
	for _, rt := range routes {
		// A key with every permission but this one.
		var others auth.Grants
		for _, gr := range mustPreset(t, "admin", nil) {
			if gr.Permission != rt.perm {
				others = append(others, gr)
			}
		}
		without := e.mint("without-"+strings.ReplaceAll(string(rt.perm), ":", "-")+"-"+rt.method+strings.ReplaceAll(rt.path, "/", "-"), others, nil)
		code, body, _ := e.do(without, rt.method, rt.path, []byte(rt.body))
		if code != http.StatusForbidden || !strings.Contains(errorText(body), string(rt.perm)) {
			t.Errorf("%s %s without %s = %d %s, want 403 naming it", rt.method, rt.path, rt.perm, code, body)
		}
		if code, body, _ := e.do(e.admin, rt.method, rt.path, []byte(rt.body)); code == http.StatusForbidden || code == http.StatusUnauthorized {
			t.Errorf("%s %s with every permission = %d %s", rt.method, rt.path, code, body)
		}
		if code, _, _ := e.do("", rt.method, rt.path, []byte(rt.body)); code != http.StatusUnauthorized {
			t.Errorf("%s %s with no key = %d, want 401", rt.method, rt.path, code)
		}
	}
}
