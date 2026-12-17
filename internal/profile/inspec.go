// Package profile reads what an uploaded InSpec profile tarball says about
// itself: its inspec.yml.
package profile

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Info is a profile's identity and description, from its inspec.yml.
type Info struct {
	Name       string
	Version    string
	Title      string
	Summary    string
	Maintainer string
	Metadata   json.RawMessage // the whole inspec.yml, as JSON
}

// InvalidError reports a tarball that isn't a usable InSpec profile. Its
// message is meant for the uploader.
type InvalidError struct{ msg string }

func (e *InvalidError) Error() string { return e.msg }

func invalid(format string, args ...any) error {
	return &InvalidError{msg: fmt.Sprintf(format, args...)}
}

// maxInspecYML caps the inspec.yml read into memory.
const maxInspecYML = 64 << 10

var (
	profileName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	profileVersion = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`)
)

// Read reads a gzipped tar of an InSpec profile, as `inspec archive` writes
// it, and returns what its inspec.yml says. Every failure to read the
// tarball as a profile is an *InvalidError, with a message for the uploader.
//
// It refuses what InSpec on a node couldn't run, so a broken tarball fails
// here rather than on every node's scan:
//
//   - InSpec takes the deepest folder that holds every file in the archive
//     as the profile (inspec-core's RelativeFileProvider), and needs an
//     inspec.yml directly in it. So inspec.yml is at the root, as `inspec
//     archive` writes it, or in a folder that holds everything else, as
//     `tar czf p.tar.gz p/` writes it. One stray file beside that folder
//     makes the root the profile, and the root has no inspec.yml.
//   - macOS tar adds an AppleDouble file, "._<name>", for each file with
//     extended attributes, such as the quarantine flag a browser sets. The
//     one for the folder is such a stray file, and InSpec loads the ones
//     under controls/ and libraries/ as Ruby.
//
// Every entry must also stay inside the archive: an absolute path, a ".."
// segment, or a link pointing outside is refused, since nodes unpack these
// tarballs.
func Read(r io.Reader) (Info, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return Info{}, invalid("not a gzip file: upload a .tar.gz, as `inspec archive` writes")
	}
	defer func() { _ = gz.Close() }()

	var l layout
	var appleDouble string // the first
	appleDoubles := 0
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Info{}, invalid("not a readable tar archive: %v", err)
		}
		name, ok := safePath(hdr.Name)
		if !ok {
			return Info{}, invalid("unsafe path %q in the archive", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeSymlink, tar.TypeLink:
			if !safeLink(name, hdr.Linkname) {
				return Info{}, invalid("unsafe link %q -> %q in the archive", hdr.Name, hdr.Linkname)
			}
			continue
		case tar.TypeReg:
		default:
			// InSpec reads only regular files.
			continue
		}
		// InSpec skips these too.
		if name == "." || name == "pax_global_header" {
			continue
		}
		if strings.HasPrefix(path.Base(name), "._") {
			if appleDoubles == 0 {
				appleDouble = name
			}
			appleDoubles++
		}
		if !l.add(name) {
			continue
		}
		// This inspec.yml is in the profile's folder as known so far.
		body, err := io.ReadAll(io.LimitReader(tr, maxInspecYML+1))
		if err != nil {
			return Info{}, invalid("reading %s: %v", hdr.Name, err)
		}
		if len(body) > maxInspecYML {
			return Info{}, invalid("%s is larger than %d bytes", hdr.Name, maxInspecYML)
		}
		l.yml = body
	}

	switch {
	case appleDoubles > 0:
		what := fmt.Sprintf("a macOS metadata file, %s, which breaks", appleDouble)
		if appleDoubles > 1 {
			what = fmt.Sprintf("%d macOS metadata files, such as %s, which break", appleDoubles, appleDouble)
		}
		return Info{}, invalid("the archive holds %s InSpec: macOS tar adds one for each file with extended "+
			"attributes. Build the tarball with `inspec archive`, or tar with COPYFILE_DISABLE=1", what)
	case l.files == 0:
		return Info{}, invalid("the archive holds no files")
	case l.yml == nil:
		return Info{}, invalid("%s", l.problem())
	}
	return parseInspecYML(l.yml)
}

// maxListed caps how many names a layout keeps for its error messages.
const maxListed = 3

// layout works out, a file at a time, the folder InSpec will take as the
// profile: the deepest one that holds every file. Its memory doesn't grow
// with the archive.
type layout struct {
	files    int
	prefix   string   // the folder so far: "" for the root, else "a/b/"
	children []string // the first few names directly in prefix; folders end in "/"
	yml      []byte   // prefix's inspec.yml, once read
	ymlDir   string   // the folder yml came from
	shallow  []string // the first few of the shallowest inspec.yml files
	ymlDepth int      // their depth
}

// add records a regular file, and reports whether it's an inspec.yml in the
// profile's folder as known so far, whose contents the caller should then
// store in yml. One deeper down can never become the profile's: the folder
// only gets shallower.
func (l *layout) add(name string) bool {
	dir := ""
	if d := path.Dir(name); d != "." {
		dir = d + "/"
	}
	switch {
	case l.files == 0:
		l.prefix = dir
	case !strings.HasPrefix(dir, l.prefix):
		// Everything so far is under one name directly in the new prefix.
		old := l.prefix
		l.prefix = commonFolder(l.prefix, dir)
		l.children = []string{firstPart(strings.TrimPrefix(old, l.prefix))}
	}
	l.files++
	if c := firstPart(strings.TrimPrefix(name, l.prefix)); !contains(l.children, c) && len(l.children) < maxListed {
		l.children = append(l.children, c)
	}
	if l.ymlDir != l.prefix {
		l.yml = nil
	}

	if path.Base(name) != "inspec.yml" {
		return false
	}
	depth := strings.Count(name, "/")
	switch {
	case len(l.shallow) == 0 || depth < l.ymlDepth:
		l.shallow, l.ymlDepth = []string{name}, depth
	case depth == l.ymlDepth && len(l.shallow) < maxListed:
		l.shallow = append(l.shallow, name)
	}
	if dir != l.prefix {
		return false
	}
	l.ymlDir = dir
	return true
}

// problem explains why the profile's folder has no inspec.yml.
func (l *layout) problem() string {
	if len(l.shallow) == 0 {
		return "no inspec.yml in the archive"
	}
	if len(l.shallow) > 1 {
		return fmt.Sprintf("more than one profile in the archive (%s): upload one profile per tarball",
			listed(l.shallow, len(l.shallow)))
	}
	// The only inspec.yml is deeper than the folder holding every file, so
	// some name directly in that folder isn't on the way to it.
	folder := path.Dir(l.shallow[0]) + "/"
	toward := firstPart(strings.TrimPrefix(folder, l.prefix))
	for _, c := range l.children {
		if c != toward {
			return fmt.Sprintf("%s is outside %s, the folder holding inspec.yml: "+
				"InSpec needs every file of the profile inside that folder", l.prefix+c, folder)
		}
	}
	return fmt.Sprintf("inspec.yml is in %s, but not every file is", folder)
}

// commonFolder returns the deepest folder holding both a and b, each "" or
// ending in "/".
func commonFolder(a, b string) string {
	n := 0
	for i := 0; i < len(a) && i < len(b) && a[i] == b[i]; i++ {
		if a[i] == '/' {
			n = i + 1
		}
	}
	return a[:n]
}

// firstPart returns rel's first path element, with a trailing "/" if more
// follows.
func firstPart(rel string) string {
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		return rel[:i+1]
	}
	return rel
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// listed names the first few of n names, and how many more there are.
func listed(names []string, n int) string {
	shown := names
	if len(shown) > maxListed {
		shown = shown[:maxListed]
	}
	s := strings.Join(shown, ", ")
	if n > len(shown) {
		s += fmt.Sprintf(" and %d more", n-len(shown))
	}
	return s
}

// safePath cleans an entry name and reports whether it stays inside the
// archive.
func safePath(name string) (string, bool) {
	if strings.HasPrefix(name, "/") || strings.Contains(name, `\`) {
		return "", false
	}
	clean := path.Clean(strings.TrimPrefix(name, "./"))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

// safeLink reports whether a link at name pointing to target stays inside
// the archive.
func safeLink(name, target string) bool {
	if strings.HasPrefix(target, "/") {
		return false
	}
	// This is the traversal check itself: path.Join only combines two archive
	// entry names, nothing opens a file here, and safePath refuses any result
	// that leaves the archive.
	_, ok := safePath(path.Join(path.Dir(name), target)) // nosemgrep: go-path-traversal
	return ok
}

func parseInspecYML(body []byte) (Info, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return Info{}, invalid("inspec.yml is not valid YAML: %v", err)
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return Info{}, invalid("inspec.yml must be a YAML mapping (name: ..., version: ...)")
	}
	top := doc.Content[0]

	// Scalars are taken as written: YAML would read `version: 1.10` as the
	// number 1.1.
	scalars := map[string]string{}
	for i := 0; i+1 < len(top.Content); i += 2 {
		k, v := top.Content[i], top.Content[i+1]
		if v.Kind == yaml.ScalarNode {
			scalars[k.Value] = strings.TrimSpace(v.Value)
		}
	}
	info := Info{
		Name:       scalars["name"],
		Version:    scalars["version"],
		Title:      scalars["title"],
		Summary:    scalars["summary"],
		Maintainer: scalars["maintainer"],
	}
	switch {
	case info.Name == "":
		return Info{}, invalid("inspec.yml has no name")
	case info.Version == "":
		return Info{}, invalid("inspec.yml has no version")
	case !profileName.MatchString(info.Name):
		return Info{}, invalid("invalid profile name %q: use letters, digits, '_', '.' or '-'", info.Name)
	case !profileVersion.MatchString(info.Version) || strings.Contains(info.Version, ".."):
		return Info{}, invalid("invalid profile version %q", info.Version)
	}

	var whole any
	if err := top.Decode(&whole); err != nil {
		return Info{}, invalid("inspec.yml: %v", err)
	}
	meta, err := json.Marshal(jsonable(whole))
	if err != nil {
		return Info{}, invalid("inspec.yml can't be stored as JSON: %v", err)
	}
	info.Metadata = meta
	return info, nil
}

// jsonable converts what yaml.v3 decodes into something encoding/json can
// marshal: a mapping with non-string keys becomes one keyed by their text.
func jsonable(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = jsonable(x)
		}
		return t
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[fmt.Sprint(k)] = jsonable(x)
		}
		return out
	case []any:
		for i, x := range t {
			t[i] = jsonable(x)
		}
		return t
	}
	return v
}

// IsInvalid reports whether err is an *InvalidError.
func IsInvalid(err error) bool {
	var e *InvalidError
	return errors.As(err, &e)
}
