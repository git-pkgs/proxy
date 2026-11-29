package mirror

import (
	"context"
	"slices"
	"testing"
)

func sbomItems(t *testing.T, data []byte) []string {
	t.Helper()
	var items []string
	err := (&SBOMSource{Data: data}).Enumerate(context.Background(), func(pv PackageVersion) error {
		items = append(items, pv.String())
		return nil
	})
	if err != nil {
		t.Fatalf("Enumerate() error = %v", err)
	}
	return items
}

// TestSBOMSourceCycloneDXNestedComponents checks that packages listed below
// another component are mirrored too.
func TestSBOMSourceCycloneDXNestedComponents(t *testing.T) {
	bom := map[string]any{
		"bomFormat":   "CycloneDX",
		"specVersion": "1.5",
		"components": []map[string]any{
			{
				"type": "library", "name": "lodash", "version": "4.17.21", "purl": "pkg:npm/lodash@4.17.21",
				"components": []map[string]any{
					{
						"type": "library", "name": "inner", "version": "2.0.0", "purl": "pkg:npm/inner@2.0.0",
						"components": []map[string]any{
							{"type": "library", "name": "innermost", "version": "3.0.0", "purl": "pkg:npm/innermost@3.0.0"},
						},
					},
				},
			},
			// A component without a PURL still has its children read.
			{
				"type": "application", "name": "group",
				"components": []map[string]any{
					{"type": "library", "name": "serde", "version": "1.0.0", "purl": "pkg:cargo/serde@1.0.0"},
				},
			},
		},
	}

	got := sbomItems(t, marshalJSON(t, bom))
	slices.Sort(got)
	want := []string{
		"pkg:cargo/serde@1.0.0",
		"pkg:npm/inner@2.0.0",
		"pkg:npm/innermost@3.0.0",
		"pkg:npm/lodash@4.17.21",
	}
	if !slices.Equal(got, want) {
		t.Errorf("items = %v, want %v", got, want)
	}
}

// TestSBOMSourceDeduplicatesPURLs checks that a package an SBOM lists more
// than once is mirrored once, in the order it first appears.
func TestSBOMSourceDeduplicatesPURLs(t *testing.T) {
	cyclonedx := map[string]any{
		"bomFormat":   "CycloneDX",
		"specVersion": "1.5",
		"components": []map[string]any{
			{"type": "library", "name": "lodash", "version": "4.17.21", "purl": "pkg:npm/lodash@4.17.21"},
			{
				"type": "library", "name": "serde", "version": "1.0.0", "purl": "pkg:cargo/serde@1.0.0",
				"components": []map[string]any{
					{"type": "library", "name": "lodash", "version": "4.17.21", "purl": "pkg:npm/lodash@4.17.21"},
				},
			},
			{"type": "library", "name": "serde", "version": "1.0.0", "purl": "pkg:cargo/serde@1.0.0"},
			// Another version is another item.
			{"type": "library", "name": "lodash", "version": "4.17.20", "purl": "pkg:npm/lodash@4.17.20"},
		},
	}
	spdxPackage := func(id, name, version, locator string) map[string]any {
		return map[string]any{
			"SPDXID": id, "name": name, "versionInfo": version, "downloadLocation": "NOASSERTION",
			"externalRefs": []map[string]any{
				{"referenceCategory": "PACKAGE-MANAGER", "referenceType": "purl", "referenceLocator": locator},
			},
		}
	}
	spdx := map[string]any{
		"spdxVersion": "SPDX-2.3", "dataLicense": "CC0-1.0", "SPDXID": "SPDXRef-DOCUMENT", "name": "test",
		"documentNamespace": "https://example.com/test",
		"packages": []map[string]any{
			spdxPackage("SPDXRef-a", "lodash", "4.17.21", "pkg:npm/lodash@4.17.21"),
			spdxPackage("SPDXRef-b", "serde", "1.0.0", "pkg:cargo/serde@1.0.0"),
			// The version comes from versionInfo here, and names the same package.
			spdxPackage("SPDXRef-c", "lodash", "4.17.21", "pkg:npm/lodash"),
			spdxPackage("SPDXRef-d", "lodash", "4.17.20", "pkg:npm/lodash@4.17.20"),
		},
	}

	want := []string{"pkg:npm/lodash@4.17.21", "pkg:cargo/serde@1.0.0", "pkg:npm/lodash@4.17.20"}
	for name, doc := range map[string]map[string]any{"cyclonedx": cyclonedx, "spdx": spdx} {
		t.Run(name, func(t *testing.T) {
			if got := sbomItems(t, marshalJSON(t, doc)); !slices.Equal(got, want) {
				t.Errorf("items = %v, want %v", got, want)
			}
		})
	}
}
