package httpapi

import (
	"encoding/json"
	"io/fs"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestDashboardPathsRelative keeps the dashboard working behind a reverse
// proxy that mounts dscd under a prefix (e.g. https://host/dsc/): every URL
// the page uses must be relative, so it resolves against the prefix.
func TestDashboardPathsRelative(t *testing.T) {
	absolute := regexp.MustCompile("[\"'`(]/(api/|[a-z][a-z0-9_-]*\\.(js|css|svg|webmanifest|html))")
	err := fs.WalkDir(webFS, "web", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := webFS.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range absolute.FindAll(b, -1) {
			t.Errorf("%s: absolute path %q breaks under a proxy prefix", p, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestPWAAssets checks that what the manifest and the service worker name
// exists, and that the worker is served as JavaScript (browsers refuse
// anything else).
func TestPWAAssets(t *testing.T) {
	b, err := webFS.ReadFile("web/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		StartURL string `json:"start_url"`
		Display  string `json:"display"`
		Icons    []struct {
			Src, Sizes, Purpose string
		} `json:"icons"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.StartURL != "./" || m.Display != "standalone" {
		t.Errorf("start_url %q, display %q", m.StartURL, m.Display)
	}
	sizes := map[string]bool{}
	for _, ic := range m.Icons {
		if _, err := fs.Stat(webFS, "web/"+ic.Src); err != nil {
			t.Errorf("manifest icon %s: %v", ic.Src, err)
		}
		sizes[ic.Sizes+" "+ic.Purpose] = true
	}
	for _, want := range []string{"192x192 any", "512x512 any", "512x512 maskable"} {
		if !sizes[want] {
			t.Errorf("manifest has no %s icon", want)
		}
	}

	sw, err := webFS.ReadFile("web/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	shell := regexp.MustCompile(`const SHELL = \[([^\]]*)\]`).FindSubmatch(sw)
	if shell == nil {
		t.Fatal("sw.js: no SHELL list")
	}
	for _, q := range regexp.MustCompile(`"([^"]*)"`).FindAllSubmatch(shell[1], -1) {
		if p := string(q[1]); p != "./" {
			if _, err := fs.Stat(webFS, "web/"+p); err != nil {
				t.Errorf("sw.js precaches %s: %v", p, err)
			}
		}
	}

	rec := httptest.NewRecorder()
	staticHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/sw.js", nil))
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || !strings.Contains(ct, "javascript") {
		t.Errorf("GET /sw.js = %d %q", rec.Code, ct)
	}
}
