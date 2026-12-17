package profile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type entry struct {
	name, body string
	typ        byte
	link       string
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: typ, Linkname: e.link}
		if typ != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const baselineYML = `name: baseline
title: Cinc baseline
maintainer: Security team
summary: Checks every server should pass
version: 1.2.0
supports:
  - platform: unix
depends:
  - name: helpers
    path: ../helpers
`

func TestReadFindsInspecYML(t *testing.T) {
	for _, tc := range []struct {
		what    string
		entries []entry
	}{
		// What `inspec archive` writes.
		{"at the root", []entry{{name: "inspec.yml", body: baselineYML}, {name: "controls/files.rb", body: "control 'x' do\nend\n"}}},
		{"at ./ the root", []entry{{name: "./inspec.yml", body: baselineYML}}},
		// What `tar czf baseline.tar.gz baseline/` writes.
		{"in one top-level directory", []entry{{name: "baseline/", typ: tar.TypeDir}, {name: "baseline/inspec.yml", body: baselineYML}}},
		// A vendored dependency's inspec.yml is deeper, and isn't the profile's.
		{"with a vendored dependency", []entry{{name: "vendor/abc/inspec.yml", body: "name: helpers\nversion: 9.9.9\n"}, {name: "inspec.yml", body: baselineYML}}},
		{"in a folder, after a vendored dependency", []entry{
			{name: "baseline/vendor/abc/inspec.yml", body: "name: helpers\nversion: 9.9.9\n"},
			{name: "baseline/inspec.yml", body: baselineYML},
			{name: "baseline/controls/files.rb", body: "x"},
		}},
		// InSpec takes the deepest folder holding every file as the profile.
		{"two folders down", []entry{{name: "a/b/inspec.yml", body: baselineYML}, {name: "a/b/controls/files.rb", body: "x"}}},
		// InSpec reads only regular files, so a directory or link beside the
		// profile's folder doesn't move it.
		{"beside a directory and a link", []entry{
			{name: "other/", typ: tar.TypeDir},
			{name: "baseline/inspec.yml", body: baselineYML},
			{name: "latest", typ: tar.TypeSymlink, link: "baseline"},
		}},
	} {
		info, err := Read(bytes.NewReader(tarball(t, tc.entries...)))
		if err != nil {
			t.Errorf("%s: Read: %v", tc.what, err)
			continue
		}
		if info.Name != "baseline" || info.Version != "1.2.0" || info.Title != "Cinc baseline" ||
			info.Summary != "Checks every server should pass" || info.Maintainer != "Security team" {
			t.Errorf("%s: Read = %+v", tc.what, info)
		}
		var meta map[string]any
		if err := json.Unmarshal(info.Metadata, &meta); err != nil || meta["supports"] == nil {
			t.Errorf("%s: Metadata = %s (%v), want the whole inspec.yml as JSON", tc.what, info.Metadata, err)
		}
	}
}

// YAML reads `version: 1.10` as the number 1.1. The version is the text
// written in the file.
func TestReadKeepsVersionAsWritten(t *testing.T) {
	info, err := Read(bytes.NewReader(tarball(t, entry{name: "inspec.yml", body: "name: p\nversion: 1.10\n"})))
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "1.10" {
		t.Errorf("Version = %q, want 1.10", info.Version)
	}
}

// macOSTarball is laid out as macOS tar writes `tar czf baseline.tar.gz
// baseline/` when each file carries com.apple.quarantine.
func macOSTarball(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	quarantine := map[string]string{"LIBARCHIVE.xattr.com.apple.quarantine": "MDA4MzswMDAwMDAwMDtFZGdlOw"}
	for _, e := range []struct {
		name, body string
		typ        byte
	}{
		{"._baseline", "\x00\x05\x16\x07", tar.TypeReg},
		{"baseline/", "", tar.TypeDir},
		{"baseline/._inspec.yml", "\x00\x05\x16\x07", tar.TypeReg},
		{"baseline/inspec.yml", baselineYML, tar.TypeReg},
		{"baseline/controls/._files.rb", "\x00\x05\x16\x07", tar.TypeReg},
		{"baseline/controls/files.rb", "x", tar.TypeReg},
	} {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: e.typ, Format: tar.FormatPAX}
		if !strings.Contains(e.name, "._") {
			hdr.PAXRecords = quarantine
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadRefusesBadTarballs(t *testing.T) {
	for _, tc := range []struct {
		what string
		data []byte
		want string
	}{
		{"not gzip", []byte("plain text"), "not a gzip"},
		{"no inspec.yml", tarball(t, entry{name: "controls/x.rb", body: "x"}), "no inspec.yml"},
		{"two candidates", tarball(t, entry{name: "a/inspec.yml", body: baselineYML}, entry{name: "b/inspec.yml", body: baselineYML}), "more than one"},
		{"empty", tarball(t, entry{name: "baseline/", typ: tar.TypeDir}), "no files"},
		// One stray file beside the profile's folder makes the root the
		// profile, and InSpec finds no inspec.yml there.
		{"a file beside the folder", tarball(t,
			entry{name: "baseline/inspec.yml", body: baselineYML},
			entry{name: "baseline/controls/files.rb", body: "x"},
			entry{name: "README.md", body: "x"},
		), "README.md is outside baseline/"},
		{"a file before the folder", tarball(t,
			entry{name: ".DS_Store", body: "x"},
			entry{name: "baseline/inspec.yml", body: baselineYML},
		), ".DS_Store is outside baseline/"},
		{"inspec.yml below the files", tarball(t,
			entry{name: "repo/README.md", body: "x"},
			entry{name: "repo/baseline/inspec.yml", body: baselineYML},
		), "repo/README.md is outside repo/baseline/"},
		// What macOS tar writes for a folder whose files carry a browser's
		// quarantine flag: an AppleDouble "._" file for each, and the
		// attribute itself in a PAX header, which is harmless.
		{"macOS metadata files", macOSTarball(t), "3 macOS metadata files, such as ._baseline,"},
		{"a nested macOS metadata file", tarball(t,
			entry{name: "inspec.yml", body: baselineYML},
			entry{name: "controls/._files.rb", body: "\x00\x05\x16\x07"},
		), "a macOS metadata file, controls/._files.rb, which breaks"},
		{"no name", tarball(t, entry{name: "inspec.yml", body: "version: 1.0.0\n"}), "has no name"},
		{"no version", tarball(t, entry{name: "inspec.yml", body: "name: p\n"}), "has no version"},
		{"bad name", tarball(t, entry{name: "inspec.yml", body: "name: a/b\nversion: 1.0.0\n"}), "invalid profile name"},
		{"bad version", tarball(t, entry{name: "inspec.yml", body: "name: p\nversion: ../1\n"}), "invalid profile version"},
		{"not yaml", tarball(t, entry{name: "inspec.yml", body: "name: [unclosed\n"}), "inspec.yml"},
		{"not a mapping", tarball(t, entry{name: "inspec.yml", body: "- just\n- a list\n"}), "inspec.yml"},
		{"escaping path", tarball(t, entry{name: "inspec.yml", body: baselineYML}, entry{name: "../evil.rb", body: "x"}), "unsafe path"},
		{"absolute path", tarball(t, entry{name: "inspec.yml", body: baselineYML}, entry{name: "/etc/evil", body: "x"}), "unsafe path"},
		{"escaping link", tarball(t, entry{name: "inspec.yml", body: baselineYML}, entry{name: "l", typ: tar.TypeSymlink, link: "../../etc/passwd"}), "unsafe link"},
		{"oversized inspec.yml", tarball(t, entry{name: "inspec.yml", body: "name: p\nversion: 1.0.0\n# " + strings.Repeat("x", maxInspecYML) + "\n"}), "larger than"},
	} {
		_, err := Read(bytes.NewReader(tc.data))
		var invalid *InvalidError
		if !errors.As(err, &invalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Read = %v, want an InvalidError mentioning %q", tc.what, err, tc.want)
		}
	}
}
