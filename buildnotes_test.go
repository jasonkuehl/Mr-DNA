package main

import (
	"errors"
	"strings"
	"testing"
)

func TestBuildFromLabels(t *testing.T) {
	b := buildFromLabels(
		map[string]string{"org.opencontainers.image.revision": "2E32E25D6AAA9977B0EFCDEB1CFD2627E0ED4731"},
		map[string]string{"org.opencontainers.image.revision": "../../evil", "org.label-schema.vcs-ref": "4ba00de958", "org.opencontainers.image.version": "latest"})
	if b.OldRev != "2e32e25d6aaa9977b0efcdeb1cfd2627e0ed4731" || b.NewRev != "4ba00de958" || b.NewVersion != "latest" {
		t.Fatalf("%+v (non-hex revision labels must be ignored)", b)
	}
}

func TestBuildNotes(t *testing.T) {
	base := Notes{SourceURL: "https://github.com/qdm12/gluetun", URL: "https://github.com/qdm12/gluetun/releases"}
	rels := []release{
		{TagName: "v3.42.0-rc1", Prerelease: true},
		{TagName: "v3.41.3", Body: "fixes", HTMLURL: "https://github.com/qdm12/gluetun/releases/tag/v3.41.3"},
	}
	cmp := &compared{Total: 3}
	for _, c := range []struct{ sha, msg string }{{"aaaaaaa1", "first"}, {"bbbbbbb2", "second\n\nbody"}, {"ccccccc3", "third"}} {
		cmp.Commits = append(cmp.Commits, struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
			} `json:"commit"`
		}{SHA: c.sha})
		cmp.Commits[len(cmp.Commits)-1].Commit.Message = c.msg
	}

	// latest built from a commit: commits listed newest first, release as context only
	n := buildNotes(base, rels, nil, cmp, nil, Build{OldRev: "2e32e25d6a", NewRev: "4ba00de958", NewVersion: "latest"})
	if !strings.Contains(n.Text, "Not a release: a build of commit `4ba00de`") || !strings.Contains(n.Text, "3 commits since your build") ||
		strings.Index(n.Text, "third") > strings.Index(n.Text, "first") || strings.Contains(n.Text, "body") ||
		!strings.Contains(n.Text, "Newest release: [v3.41.3]") || strings.Contains(n.Text, "fixes") {
		t.Errorf("commit build notes:\n%s", n.Text)
	}
	if n.URL != "https://github.com/qdm12/gluetun/compare/2e32e25d6a...4ba00de958" {
		t.Errorf("url %s", n.URL)
	}

	// a release tag rebuilt (e.g. v3 for a base image fix): that release's notes
	n = buildNotes(base, rels, nil, nil, nil, Build{OldRev: "3d1e20c555", NewRev: "3d1e20c555", NewVersion: "v3.41.3"})
	if !strings.Contains(n.Text, "Rebuild of release **v3.41.3**") || !strings.Contains(n.Text, "fixes") || !strings.HasSuffix(n.URL, "/tag/v3.41.3") {
		t.Errorf("release rebuild: %s %s", n.Text, n.URL)
	}

	// same commit, no version label: base image only
	n = buildNotes(base, rels, nil, nil, nil, Build{OldRev: "abcdef1234", NewRev: "abcdef1"})
	if !strings.Contains(n.Text, "same commit `abcdef1`") {
		t.Errorf("same commit: %s", n.Text)
	}

	// compare failed: say so, keep the link
	n = buildNotes(base, nil, errors.New("rate limited"), nil, errors.New("HTTP 403"), Build{OldRev: "1111111", NewRev: "2222222"})
	if !strings.Contains(n.Text, "Couldn't list the commits in between: HTTP 403") || !strings.Contains(n.URL, "/compare/1111111...2222222") {
		t.Errorf("compare error: %s %s", n.Text, n.URL)
	}

	// no revision labels at all
	n = buildNotes(base, rels, nil, nil, nil, Build{})
	if !strings.Contains(n.Text, "doesn't say which commit") {
		t.Errorf("unlabelled: %s", n.Text)
	}
}
