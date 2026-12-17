package auth

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Permission names one kind of action a key may take.
type Permission string

// The permissions a key can hold. profiles:write and profiles:delete are
// scoped to owner namespaces; the rest apply to the key's whole org.
// Migration 00009 gave retention:admin to every key that held keys:admin
// when it was added.
//
// reports:write-any-org is the one exception to org scoping: a key holding
// it may file a run under whatever org the report names, as the one key
// cinc-server-ng forwards every org's reports with needs. It reaches past
// the key's org, so only the CLI grants it (see CLIOnly), and no preset
// includes it.
const (
	ReportsWrite    Permission = "reports:write"         // ingest chef-client and InSpec reports
	ReportsAnyOrg   Permission = "reports:write-any-org" // with reports:write, file runs under any org they name
	ReportsRead     Permission = "reports:read"          // read nodes, runs, compliance reports, search
	ProfilesRead    Permission = "profiles:read"         // list namespaces and profiles, download tarballs
	ProfilesWrite   Permission = "profiles:write"        // upload a profile version (per namespace)
	ProfilesDelete  Permission = "profiles:delete"       // delete a profile version (per namespace)
	NamespacesAdmin Permission = "namespaces:admin"      // create and delete namespaces
	KeysAdmin       Permission = "keys:admin"            // create, list, and revoke keys
	RetentionAdmin  Permission = "retention:admin"       // read and change the org's report retention settings
)

// AllPermissions lists every permission, in display order.
var AllPermissions = []Permission{
	ReportsWrite, ReportsAnyOrg, ReportsRead, ProfilesRead, ProfilesWrite, ProfilesDelete, NamespacesAdmin, KeysAdmin, RetentionAdmin,
}

// AllNamespaces, as a grant's namespace, covers every namespace in the org.
const AllNamespaces = "*"

// Known reports whether p is one of AllPermissions.
func (p Permission) Known() bool { return slices.Contains(AllPermissions, p) }

// CLIOnly reports whether only the CLI may grant p: the HTTP API refuses
// it, so a keys:admin key can't hand out more than its own org.
func (p Permission) CLIOnly() bool { return p == ReportsAnyOrg }

// NamespaceScoped reports whether grants of p name the namespaces they cover.
func (p Permission) NamespaceScoped() bool { return p == ProfilesWrite || p == ProfilesDelete }

// Grant is one permission a key holds. Namespaces lists the namespaces a
// namespace-scoped permission covers, or [AllNamespaces]; it is empty for
// every other permission.
type Grant struct {
	Permission Permission `json:"permission"`
	Namespaces []string   `json:"namespaces,omitempty"`
}

// Grants is everything a key may do.
type Grants []Grant

// Has reports whether g includes p at all, whatever namespaces it covers.
// Routes check this; handlers then check the namespace with Allows.
func (g Grants) Has(p Permission) bool {
	return slices.ContainsFunc(g, func(gr Grant) bool { return gr.Permission == p })
}

// Allows reports whether g permits p, in namespace for a namespace-scoped
// permission (namespace is ignored otherwise).
func (g Grants) Allows(p Permission, namespace string) bool {
	for _, gr := range g {
		if gr.Permission != p {
			continue
		}
		if !p.NamespaceScoped() {
			return true
		}
		if namespace != "" && (slices.Contains(gr.Namespaces, AllNamespaces) || slices.Contains(gr.Namespaces, namespace)) {
			return true
		}
	}
	return false
}

// Normalize merges grants of the same permission, sorts namespaces, and
// orders grants as AllPermissions does. A namespace list holding
// AllNamespaces becomes just that.
func (g Grants) Normalize() Grants {
	byPerm := map[Permission][]string{}
	seen := map[Permission]bool{}
	for _, gr := range g {
		seen[gr.Permission] = true
		byPerm[gr.Permission] = append(byPerm[gr.Permission], gr.Namespaces...)
	}
	order := slices.Clone(AllPermissions)
	for p := range seen {
		if !p.Known() {
			order = append(order, p) // kept, so Validate can report it
		}
	}
	var out Grants
	for _, p := range order {
		if !seen[p] {
			continue
		}
		ns := byPerm[p]
		slices.Sort(ns)
		ns = slices.Compact(ns)
		if slices.Contains(ns, AllNamespaces) {
			ns = []string{AllNamespaces}
		}
		if len(ns) == 0 {
			ns = nil
		}
		out = append(out, Grant{Permission: p, Namespaces: ns})
	}
	return out
}

// Validate reports the first problem with g: no permissions, an unknown
// permission, namespaces on a permission that takes none, a
// namespace-scoped permission without any, a malformed namespace name, or
// reports:write-any-org without reports:write.
func (g Grants) Validate() error {
	if len(g) == 0 {
		return errors.New("no permissions given")
	}
	if g.Has(ReportsAnyOrg) && !g.Has(ReportsWrite) {
		return fmt.Errorf("%s only widens %s, so it needs that too", ReportsAnyOrg, ReportsWrite)
	}
	for _, gr := range g {
		if !gr.Permission.Known() {
			return fmt.Errorf("unknown permission %q", gr.Permission)
		}
		if !gr.Permission.NamespaceScoped() {
			if len(gr.Namespaces) > 0 {
				return fmt.Errorf("%s is not namespace-scoped, so it takes no namespaces", gr.Permission)
			}
			continue
		}
		if len(gr.Namespaces) == 0 {
			return fmt.Errorf("%s needs at least one namespace (or %s for all)", gr.Permission, AllNamespaces)
		}
		for _, ns := range gr.Namespaces {
			if ns != AllNamespaces && !ValidNamespaceName(ns) {
				return fmt.Errorf("invalid namespace %q", ns)
			}
		}
	}
	return nil
}

// String renders g as ParsePermissions reads it, for display:
// "reports:read; profiles:write=a,b".
func (g Grants) String() string {
	parts := make([]string, 0, len(g))
	for _, gr := range g {
		s := string(gr.Permission)
		if len(gr.Namespaces) > 0 {
			s += "=" + strings.Join(gr.Namespaces, ",")
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// ParsePermissions reads a permission list as the CLI takes it: grants
// separated by ";", each a permission, optionally followed by "=" and a
// comma-separated namespace list ("profiles:write=security,app; reports:read").
// The result is normalized and validated.
func ParsePermissions(spec string) (Grants, error) {
	var g Grants
	for _, entry := range strings.Split(spec, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		perm, rest, hasNS := strings.Cut(entry, "=")
		gr := Grant{Permission: Permission(strings.TrimSpace(perm))}
		if hasNS {
			for _, n := range strings.Split(rest, ",") {
				if n = strings.TrimSpace(n); n != "" {
					gr.Namespaces = append(gr.Namespaces, n)
				}
			}
		}
		g = append(g, gr)
	}
	g = g.Normalize()
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return g, nil
}

// PresetNames lists the presets Preset accepts, in display order.
var PresetNames = []string{"server", "ingest", "read-only", "publisher", "admin"}

// Preset returns a named preset's grants. namespaces applies to the
// publisher preset, which needs at least one; no other preset takes any.
func Preset(name string, namespaces []string) (Grants, error) {
	var g Grants
	switch name {
	case "server":
		g = Grants{{Permission: ReportsWrite}, {Permission: ProfilesRead}}
	case "ingest":
		g = Grants{{Permission: ReportsWrite}}
	case "read-only":
		g = Grants{{Permission: ReportsRead}, {Permission: ProfilesRead}}
	case "publisher":
		if len(namespaces) == 0 {
			return nil, errors.New("the publisher preset needs at least one namespace (or * for all)")
		}
		g = Grants{
			{Permission: ProfilesRead},
			{Permission: ProfilesWrite, Namespaces: slices.Clone(namespaces)},
			{Permission: ProfilesDelete, Namespaces: slices.Clone(namespaces)},
		}
	case "admin":
		for _, p := range AllPermissions {
			if p.CLIOnly() {
				continue // everything in the org, and nothing past it
			}
			gr := Grant{Permission: p}
			if p.NamespaceScoped() {
				gr.Namespaces = []string{AllNamespaces}
			}
			g = append(g, gr)
		}
	default:
		return nil, fmt.Errorf("unknown preset %q (want one of %s)", name, strings.Join(PresetNames, ", "))
	}
	if name != "publisher" && len(namespaces) > 0 {
		return nil, fmt.Errorf("the %s preset takes no namespaces", name)
	}
	g = g.Normalize()
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return g, nil
}

var namespaceName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// ValidNamespaceName reports whether s may name a namespace: 1 to 63
// lowercase letters, digits, "_", "." or "-", starting with a letter or
// digit. That keeps a namespace one URL path segment and one storage-key
// segment.
func ValidNamespaceName(s string) bool { return namespaceName.MatchString(s) }
