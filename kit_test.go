package texting

import (
	"crypto/ed25519"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

func files(t *testing.T) map[string][]byte {
	t.Helper()
	f, err := modulekit.ReadDir("package")
	if err != nil {
		t.Fatal(err)
	}
	embedded, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != len(embedded) {
		t.Fatalf("the package directory has %d files and the embedded package %d", len(f), len(embedded))
	}
	for k, v := range f {
		if string(embedded[k]) != string(v) {
			t.Fatalf("embedded %s differs from the package directory", k)
		}
	}
	return f
}

func TestPackageCheck(t *testing.T) {
	f := files(t)
	ip, err := modulekit.Installable(f)
	if err != nil {
		t.Fatalf("package/pending.yaml doesn't cover every refusal of the pinned core: %v", err)
	}
	if _, ok := ip.Files[modulekit.PendingFile]; ok {
		t.Fatal("the installable package ships pending.yaml")
	}
	if refs := modulekit.CheckAll(ip.Files); len(refs) != 0 {
		t.Fatalf("the installable package is refused: %v", refs)
	}
	for _, e := range ip.Unused {
		t.Errorf("pending %s (%s) holds nothing back: delete its entry in package/pending.yaml", e.Part(), e.Core)
	}
}

func TestPackageSign(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := files(t)
	signed, _, err := modulekit.BuildInstallable(priv, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(signed) == 0 {
		t.Fatal("empty signed package")
	}
}

func TestPackageDeclaresNoInternetAccess(t *testing.T) {
	m, err := modulekit.ParseManifest(files(t)[modulekit.ManifestFile])
	if err != nil {
		t.Fatal(err)
	}
	// The new core treats an omitted network list as legacy wildcard access.
	if m.Network == nil || len(modulekit.Network(m)) != 0 {
		t.Fatal("provider-neutral Texting must explicitly declare no internet access")
	}
}

func TestCheckSource(t *testing.T) {
	if err := modulekit.CheckSource("."); err != nil {
		t.Fatal(err)
	}
}
