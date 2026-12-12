package hex

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/git-pkgs/proxy/internal/packageurl"
	"google.golang.org/protobuf/encoding/protowire"
)

// The names and versions files list every package of a repository:
//
//	Names:    1 = packages (repeated Package), 2 = repository
//	Package:  1 = name, 3 = updated_at
//	Versions: 1 = packages (repeated Package), 2 = repository
//	Package:  1 = name, 2 = versions (repeated string),
//	          3 = retired, 5 = with_advisories (packed int32 indexes into versions)
//
// FilterNames and FilterVersions leave out what cooldown holds back. They
// copy every message they don't change byte for byte.

// Field numbers of the Versions package message.
const (
	fieldVersionsVersions       protowire.Number = 2
	fieldVersionsRetired        protowire.Number = 3
	fieldVersionsWithAdvisories protowire.Number = 5
)

// FilterNames returns a Names payload without the packages drop holds.
func FilterNames(payload []byte, drop map[string]bool) ([]byte, error) {
	if len(drop) == 0 {
		return payload, nil
	}
	return filterPackages(payload, func(pkg []byte) ([]byte, bool, error) {
		name, err := packageName(pkg)
		return pkg, !drop[name], err
	})
}

// FilterVersions returns a Versions payload without the versions withheld
// holds for each package, and without the packages that have none left.
// The indexes of retired versions and versions with advisories are moved
// to the versions kept.
func FilterVersions(payload []byte, withheld map[string]map[string]bool) ([]byte, error) {
	if len(withheld) == 0 {
		return payload, nil
	}
	return filterPackages(payload, func(pkg []byte) ([]byte, bool, error) {
		name, err := packageName(pkg)
		if err != nil || len(withheld[name]) == 0 {
			return pkg, true, err
		}
		return filterPackageVersions(pkg, withheld[name])
	})
}

// VersionsPackages returns the versions the Versions payload lists for the
// packages in names.
func VersionsPackages(payload []byte, names map[string]bool) (map[string][]string, error) {
	listed := map[string][]string{}
	_, err := filterPackages(payload, func(pkg []byte) ([]byte, bool, error) {
		name, err := packageName(pkg)
		if err != nil || !names[name] {
			return pkg, true, err
		}
		var versions []string
		err = eachField(pkg, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) error {
			if num == fieldVersionsVersions && typ == protowire.BytesType {
				versions = append(versions, string(v))
			}
			return nil
		})
		listed[name] = versions
		return pkg, true, err
	})
	return listed, err
}

// filterPackages rebuilds a Names or Versions payload with each package
// message as keep returns it, leaving out those it drops.
func filterPackages(payload []byte, keep func(pkg []byte) ([]byte, bool, error)) ([]byte, error) {
	out := make([]byte, 0, len(payload))
	for rest := payload; len(rest) > 0; {
		num, typ, n := protowire.ConsumeTag(rest)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		size := protowire.ConsumeFieldValue(num, typ, rest[n:])
		if size < 0 {
			return nil, fmt.Errorf("field %d: %w", num, protowire.ParseError(size))
		}
		field := rest[:n+size]
		rest = rest[n+size:]
		if num != 1 || typ != protowire.BytesType {
			out = append(out, field...)
			continue
		}
		pkg, _ := protowire.ConsumeBytes(field[n:])
		kept, ok, err := keep(pkg)
		if err != nil {
			return nil, err
		}
		if ok {
			out = protowire.AppendTag(out, 1, protowire.BytesType)
			out = protowire.AppendBytes(out, kept)
		}
	}
	return out, nil
}

func packageName(pkg []byte) (string, error) {
	name, err := BytesField(pkg, 1)
	if err != nil {
		return "", fmt.Errorf("package without name: %w", err)
	}
	return string(name), nil
}

// filterPackageVersions returns a Versions package message without the
// versions withheld holds, and false when none is left.
func filterPackageVersions(pkg []byte, withheld map[string]bool) ([]byte, bool, error) {
	var (
		versions []string
		retired  []int32
		advised  []int32
		other    []byte
	)
	err := eachRawField(pkg, func(num protowire.Number, typ protowire.Type, field, value []byte) error {
		switch {
		case num == fieldVersionsVersions && typ == protowire.BytesType:
			v, _ := protowire.ConsumeBytes(value)
			versions = append(versions, string(v))
		case num == fieldVersionsRetired || num == fieldVersionsWithAdvisories:
			idx, err := int32s(typ, value)
			if err != nil {
				return err
			}
			if num == fieldVersionsRetired {
				retired = append(retired, idx...)
			} else {
				advised = append(advised, idx...)
			}
		default:
			other = append(other, field...)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}

	newIndex := make([]int32, len(versions))
	var kept []string
	for i, v := range versions {
		if withheld[v] {
			newIndex[i] = -1
			continue
		}
		newIndex[i] = int32(len(kept))
		kept = append(kept, v)
	}
	if len(kept) == len(versions) {
		return pkg, true, nil
	}
	if len(kept) == 0 {
		return nil, false, nil
	}

	out := other
	for _, v := range kept {
		out = protowire.AppendTag(out, fieldVersionsVersions, protowire.BytesType)
		out = protowire.AppendString(out, v)
	}
	out = appendIndexes(out, fieldVersionsRetired, retired, newIndex)
	out = appendIndexes(out, fieldVersionsWithAdvisories, advised, newIndex)
	return out, true, nil
}

// appendIndexes appends a packed field of the indexes, moved to the
// versions kept; indexes of versions left out, or out of range, are dropped.
func appendIndexes(b []byte, num protowire.Number, indexes, newIndex []int32) []byte {
	var packed []byte
	for _, i := range indexes {
		if i < 0 || int(i) >= len(newIndex) || newIndex[i] < 0 {
			continue
		}
		packed = protowire.AppendVarint(packed, uint64(newIndex[i]))
	}
	if packed == nil {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, packed)
}

// int32s reads an int32 field, packed or not.
func int32s(typ protowire.Type, value []byte) ([]int32, error) {
	switch typ {
	case protowire.VarintType:
		v, n := protowire.ConsumeVarint(value)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		return []int32{int32(v)}, nil
	case protowire.BytesType:
		packed, n := protowire.ConsumeBytes(value)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		var out []int32
		for len(packed) > 0 {
			v, n := protowire.ConsumeVarint(packed)
			if n < 0 {
				return nil, protowire.ParseError(n)
			}
			out = append(out, int32(v))
			packed = packed[n:]
		}
		return out, nil
	}
	return nil, errors.New("index field of an unexpected wire type")
}

// eachRawField calls visit with each top-level field of a message: the
// whole field, tag included, and its value after the tag.
func eachRawField(b []byte, visit func(num protowire.Number, typ protowire.Type, field, value []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		size := protowire.ConsumeFieldValue(num, typ, b[n:])
		if size < 0 {
			return fmt.Errorf("field %d: %w", num, protowire.ParseError(size))
		}
		if err := visit(num, typ, b[:n+size], b[n:n+size]); err != nil {
			return err
		}
		b = b[n+size:]
	}
	return nil
}

// RecentPackage is a package of the Hex API's package listing sorted by
// updated_at, with the publish time of each release.
type RecentPackage struct {
	Name      string
	UpdatedAt time.Time
	Releases  map[string]time.Time
}

// RecentPackages reads a page of the Hex API package listing
// (/api/packages?sort=updated_at). A release whose inserted_at doesn't
// parse has the zero time.
func RecentPackages(body []byte) ([]RecentPackage, error) {
	var page []struct {
		Name      string       `json:"name"`
		UpdatedAt string       `json:"updated_at"`
		Releases  []APIRelease `json:"releases"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, err
	}
	out := make([]RecentPackage, 0, len(page))
	for _, p := range page {
		updated, err := time.Parse(time.RFC3339Nano, p.UpdatedAt)
		if err != nil {
			return nil, fmt.Errorf("package %s: updated_at %q: %w", p.Name, p.UpdatedAt, err)
		}
		releases := make(map[string]time.Time, len(p.Releases))
		for _, r := range p.Releases {
			inserted, err := time.Parse(time.RFC3339Nano, r.InsertedAt)
			if err != nil {
				inserted = time.Time{}
			}
			releases[r.Version] = inserted
		}
		out = append(out, RecentPackage{Name: p.Name, UpdatedAt: updated, Releases: releases})
	}
	return out, nil
}

// Withheld returns the versions of a package that cooldown holds back, by
// the publish times in o.Published, telling o.OnWithheld about each.
func Withheld(name string, versions []string, o Options) map[string]bool {
	packagePURL := packageurl.MakeString(ecosystem, name, "")
	var withheld map[string]bool
	for _, v := range versions {
		if o.withheld(packagePURL, name, v) {
			if withheld == nil {
				withheld = map[string]bool{}
			}
			withheld[v] = true
		}
	}
	return withheld
}
