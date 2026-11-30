package installer

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPackageNamedCatalogsKeepsCatalogCaches(t *testing.T) {
	i := reviewInstaller(t)
	manifests := i.Catalog.(*fakeCatalog).manifests
	m := *manifests["probe"]
	m.ID = "catalogs"
	manifests[m.ID] = &m

	cache := i.Paths.CatalogCache("upstream")
	must(t, os.MkdirAll(cache, 0755))
	index := filepath.Join(cache, "index.json")
	must(t, os.WriteFile(index, []byte("{}"), 0644))
	assertCatalogCache := func() {
		t.Helper()
		if got, err := os.ReadFile(index); err != nil || string(got) != "{}" {
			t.Fatalf("remote catalog index = %q, %v", got, err)
		}
	}

	must(t, i.Install(t.Context(), m.ID, false, nil))
	assertCatalogCache()
	cleaner := NewCleaner(i.Paths, i.Catalog, i.State)
	_, err := cleaner.Clean(m.ID, true)
	must(t, err)
	assertCatalogCache()
	must(t, i.Install(t.Context(), m.ID, true, nil))
	must(t, i.Uninstall(m.ID, false))
	assertCatalogCache()
}
