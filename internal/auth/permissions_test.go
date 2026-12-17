package auth

import (
	"reflect"
	"strings"
	"testing"
)

func TestGrantsAllows(t *testing.T) {
	g := Grants{
		{Permission: ReportsRead},
		{Permission: ProfilesWrite, Namespaces: []string{"security", "app-team"}},
		{Permission: ProfilesDelete, Namespaces: []string{"*"}},
	}
	for _, tc := range []struct {
		perm      Permission
		namespace string
		want      bool
	}{
		{ReportsRead, "", true},
		{ReportsWrite, "", false},
		{ProfilesWrite, "security", true},
		{ProfilesWrite, "app-team", true},
		{ProfilesWrite, "other", false},
		{ProfilesWrite, "", false},
		{ProfilesDelete, "anything", true},
		{KeysAdmin, "", false},
	} {
		if got := g.Allows(tc.perm, tc.namespace); got != tc.want {
			t.Errorf("Allows(%s, %q) = %v, want %v", tc.perm, tc.namespace, got, tc.want)
		}
	}
	if !g.Has(ProfilesWrite) || g.Has(KeysAdmin) {
		t.Error("Has must report whether any grant names the permission, whatever its namespaces")
	}
}

func TestPresets(t *testing.T) {
	for _, tc := range []struct {
		preset     string
		namespaces []string
		want       string
	}{
		{"server", nil, "reports:write; profiles:read"},
		{"ingest", nil, "reports:write"},
		{"read-only", nil, "reports:read; profiles:read"},
		{"publisher", []string{"security"}, "profiles:read; profiles:write=security; profiles:delete=security"},
		// admin is everything in the org, and nothing past it: no
		// reports:write-any-org.
		{"admin", nil, "reports:write; reports:read; profiles:read; profiles:write=*; profiles:delete=*; namespaces:admin; keys:admin; retention:admin"},
	} {
		g, err := Preset(tc.preset, tc.namespaces)
		if err != nil {
			t.Fatalf("Preset(%q): %v", tc.preset, err)
		}
		if got := g.String(); got != tc.want {
			t.Errorf("Preset(%q) = %q, want %q", tc.preset, got, tc.want)
		}
		if err := g.Validate(); err != nil {
			t.Errorf("Preset(%q) does not validate: %v", tc.preset, err)
		}
	}
	if _, err := Preset("publisher", nil); err == nil {
		t.Error("publisher with no namespaces must be refused")
	}
	if _, err := Preset("server", []string{"security"}); err == nil {
		t.Error("namespaces on a preset with no namespace-scoped permission must be refused")
	}
	if _, err := Preset("superuser", nil); err == nil {
		t.Error("an unknown preset must be refused")
	}
}

func TestParsePermissionsRoundTrips(t *testing.T) {
	g, err := ParsePermissions("reports:read; profiles:write=security,app-team ;profiles:read")
	if err != nil {
		t.Fatal(err)
	}
	want := Grants{
		{Permission: ReportsRead},
		{Permission: ProfilesRead},
		{Permission: ProfilesWrite, Namespaces: []string{"app-team", "security"}},
	}
	if !reflect.DeepEqual(g, want) {
		t.Fatalf("ParsePermissions = %#v, want %#v", g, want)
	}
	again, err := ParsePermissions(g.String())
	if err != nil || !reflect.DeepEqual(again, g) {
		t.Errorf("String() = %q does not parse back to the same grants: %#v, %v", g.String(), again, err)
	}
}

func TestValidateRefusesBadGrants(t *testing.T) {
	for _, tc := range []struct {
		spec, want string
	}{
		{"reports:delete", "unknown permission"},
		{"profiles:write", "needs at least one namespace"},
		{"reports:read=security", "is not namespace-scoped"},
		{"profiles:write=Security", "invalid namespace"},
		{"profiles:write=../x", "invalid namespace"},
		{"", "no permissions"},
	} {
		_, err := ParsePermissions(tc.spec)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParsePermissions(%q) = %v, want an error mentioning %q", tc.spec, err, tc.want)
		}
	}
}

// Duplicates merge, so a key's grants have one entry per permission.
func TestNormalizeMergesDuplicates(t *testing.T) {
	g := Grants{
		{Permission: ProfilesWrite, Namespaces: []string{"b"}},
		{Permission: ReportsRead},
		{Permission: ProfilesWrite, Namespaces: []string{"a", "b"}},
		{Permission: ReportsRead},
	}.Normalize()
	if got := g.String(); got != "reports:read; profiles:write=a,b" {
		t.Errorf("Normalize = %q", got)
	}
	// "*" covers every namespace, so it replaces any others.
	g = Grants{{Permission: ProfilesWrite, Namespaces: []string{"a", "*"}}}.Normalize()
	if got := g.String(); got != "profiles:write=*" {
		t.Errorf("Normalize with * = %q", got)
	}
}

func TestValidNamespaceName(t *testing.T) {
	for _, ok := range []string{"security", "app-team", "a", "cis_2.0", "0day"} {
		if !ValidNamespaceName(ok) {
			t.Errorf("ValidNamespaceName(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "*", "Security", "-x", ".x", "a/b", "a b", strings.Repeat("a", 64)} {
		if ValidNamespaceName(bad) {
			t.Errorf("ValidNamespaceName(%q) = true, want false", bad)
		}
	}
}

// reports:write-any-org reaches past the key's org, so it's CLI-only, comes
// in no preset, and means nothing without reports:write.
func TestReportsAnyOrg(t *testing.T) {
	if !ReportsAnyOrg.Known() || !ReportsAnyOrg.CLIOnly() {
		t.Fatal("reports:write-any-org must be known and CLI-only")
	}
	for _, p := range AllPermissions {
		if p != ReportsAnyOrg && p.CLIOnly() {
			t.Errorf("%s must not be CLI-only", p)
		}
	}
	for _, name := range PresetNames {
		var ns []string
		if name == "publisher" {
			ns = []string{"security"}
		}
		g, err := Preset(name, ns)
		if err != nil {
			t.Fatal(err)
		}
		if g.Has(ReportsAnyOrg) {
			t.Errorf("preset %s must not include reports:write-any-org", name)
		}
	}
	g, err := ParsePermissions("profiles:read; reports:write-any-org; reports:write")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := g.String(), "reports:write; reports:write-any-org; profiles:read"; got != want {
		t.Errorf("ParsePermissions = %q, want %q", got, want)
	}
	if _, err := ParsePermissions("reports:write-any-org; profiles:read"); err == nil {
		t.Error("reports:write-any-org without reports:write must be refused")
	}
}
