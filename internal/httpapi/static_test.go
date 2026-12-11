package httpapi

import (
	"io/fs"
	"regexp"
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
