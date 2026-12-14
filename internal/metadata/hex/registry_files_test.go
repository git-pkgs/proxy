package hex

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

type testVersionsPackage struct {
	name     string
	versions []string
	retired  []int32
	advised  []int32
}

func encodeTestVersions(packages ...testVersionsPackage) []byte {
	var b []byte
	for _, p := range packages {
		var pkg []byte
		pkg = protowire.AppendTag(pkg, 1, protowire.BytesType)
		pkg = protowire.AppendString(pkg, p.name)
		for _, v := range p.versions {
			pkg = protowire.AppendTag(pkg, 2, protowire.BytesType)
			pkg = protowire.AppendString(pkg, v)
		}
		for num, idx := range map[protowire.Number][]int32{3: p.retired, 5: p.advised} {
			if len(idx) == 0 {
				continue
			}
			var packed []byte
			for _, i := range idx {
				packed = protowire.AppendVarint(packed, uint64(i))
			}
			pkg = protowire.AppendTag(pkg, num, protowire.BytesType)
			pkg = protowire.AppendBytes(pkg, packed)
		}
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, pkg)
	}
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	return protowire.AppendString(b, "hexpm")
}

func decodeTestVersions(t *testing.T, payload []byte) []testVersionsPackage {
	t.Helper()
	var out []testVersionsPackage
	_, err := filterPackages(payload, func(pkg []byte) ([]byte, bool, error) {
		var p testVersionsPackage
		err := eachRawField(pkg, func(num protowire.Number, typ protowire.Type, _, value []byte) error {
			switch num {
			case 1:
				v, _ := protowire.ConsumeBytes(value)
				p.name = string(v)
			case 2:
				v, _ := protowire.ConsumeBytes(value)
				p.versions = append(p.versions, string(v))
			case 3, 5:
				idx, err := int32s(typ, value)
				if err != nil {
					return err
				}
				if num == 3 {
					p.retired = append(p.retired, idx...)
				} else {
					p.advised = append(p.advised, idx...)
				}
			}
			return nil
		})
		out = append(out, p)
		return pkg, true, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFilterVersions(t *testing.T) {
	payload := encodeTestVersions(
		testVersionsPackage{name: "phoenix", versions: []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0"}, retired: []int32{0, 3}, advised: []int32{2, 3}},
		testVersionsPackage{name: "fresh", versions: []string{"0.1.0"}},
		testVersionsPackage{name: "ecto", versions: []string{"3.0.0"}, retired: []int32{0}},
	)
	out, err := FilterVersions(payload, map[string]map[string]bool{
		"phoenix": {"1.1.0": true, "1.3.0": true},
		"fresh":   {"0.1.0": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := decodeTestVersions(t, out)
	want := []testVersionsPackage{
		{name: "phoenix", versions: []string{"1.0.0", "1.2.0"}, retired: []int32{0}, advised: []int32{1}},
		{name: "ecto", versions: []string{"3.0.0"}, retired: []int32{0}},
	}
	if len(got) != len(want) {
		t.Fatalf("packages = %+v", got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.name != w.name || !slices.Equal(g.versions, w.versions) || !slices.Equal(g.retired, w.retired) || !slices.Equal(g.advised, w.advised) {
			t.Errorf("package %d = %+v, want %+v", i, g, w)
		}
	}
	if repo, err := BytesField(out, 2); err != nil || string(repo) != "hexpm" {
		t.Errorf("repository = %q, %v", repo, err)
	}

	// Nothing withheld leaves the payload as it is.
	same, _ := FilterVersions(payload, nil)
	if string(same) != string(payload) {
		t.Error("payload changed without withheld versions")
	}
}

func TestFilterVersionsUnpackedIndexes(t *testing.T) {
	var pkg []byte
	pkg = protowire.AppendTag(pkg, 1, protowire.BytesType)
	pkg = protowire.AppendString(pkg, "plug")
	for _, v := range []string{"1.0.0", "2.0.0"} {
		pkg = protowire.AppendTag(pkg, 2, protowire.BytesType)
		pkg = protowire.AppendString(pkg, v)
	}
	pkg = protowire.AppendTag(pkg, 3, protowire.VarintType)
	pkg = protowire.AppendVarint(pkg, 1)
	var payload []byte
	payload = protowire.AppendTag(payload, 1, protowire.BytesType)
	payload = protowire.AppendBytes(payload, pkg)

	out, err := FilterVersions(payload, map[string]map[string]bool{"plug": {"1.0.0": true}})
	if err != nil {
		t.Fatal(err)
	}
	got := decodeTestVersions(t, out)
	if len(got) != 1 || !slices.Equal(got[0].versions, []string{"2.0.0"}) || !slices.Equal(got[0].retired, []int32{0}) {
		t.Fatalf("got %+v", got)
	}
}

func TestFilterNames(t *testing.T) {
	var payload []byte
	for _, name := range []string{"phoenix", "fresh"} {
		var pkg []byte
		pkg = protowire.AppendTag(pkg, 1, protowire.BytesType)
		pkg = protowire.AppendString(pkg, name)
		payload = protowire.AppendTag(payload, 1, protowire.BytesType)
		payload = protowire.AppendBytes(payload, pkg)
	}
	out, err := FilterNames(payload, map[string]bool{"fresh": true})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	_, _ = filterPackages(out, func(pkg []byte) ([]byte, bool, error) {
		name, err := packageName(pkg)
		names = append(names, name)
		return pkg, true, err
	})
	if !slices.Equal(names, []string{"phoenix"}) {
		t.Fatalf("names = %v", names)
	}
}

func TestRecentPackages(t *testing.T) {
	body := []byte(`[{"name":"phoenix","updated_at":"2026-12-12T10:00:00.123456Z","releases":[{"version":"1.0.0","inserted_at":"2026-12-12T10:00:00.123456Z"},{"version":"0.9.0","inserted_at":"bad"}]}]`)
	got, err := RecentPackages(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "phoenix" || got[0].UpdatedAt.IsZero() || got[0].Releases["1.0.0"].IsZero() || !got[0].Releases["0.9.0"].IsZero() {
		t.Fatalf("got %+v", got)
	}
	if _, err := RecentPackages([]byte(`[{"name":"x","updated_at":"bad"}]`)); err == nil {
		t.Fatal("accepted a package without a readable updated_at")
	}
}
