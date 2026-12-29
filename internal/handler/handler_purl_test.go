package handler

import "testing"

// Files named zope.interface-* and zope_interface-* are one PyPI project, so
// they are cached under one key. Records stored under the old spellings are
// moved by migration 027_fold_pypi_purls.
func TestPyPIPURLsFoldSeparators(t *testing.T) {
	for _, name := range []string{"zope.interface", "zope_interface", "Zope-Interface", "zope._-interface"} {
		pkg, version, err := packagePURLStrings("pypi", name, "6.0")
		if err != nil || pkg != "pkg:pypi/zope-interface" || version != "pkg:pypi/zope-interface@6.0" {
			t.Errorf("packagePURLStrings(pypi, %q) = %q, %q, %v; want pkg:pypi/zope-interface", name, pkg, version, err)
		}
	}
}
