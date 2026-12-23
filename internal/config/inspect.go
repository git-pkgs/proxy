package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// LoadStrict also checks keys inside entries with custom unmarshallers.
func LoadStrict(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}
	cfg, format, err := decodeConfig(path, data)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	checker := keyChecker{format: format}
	if format == "json" {
		err = json.Unmarshal(data, &raw)
	} else {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		err = dec.Decode(&raw)
		if err == nil && !errors.Is(dec.Decode(new(yaml.Node)), io.EOF) {
			return nil, errors.New("expected a single YAML document")
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, safeYAMLError(err)
	}
	if err := checker.checkKeys(raw, reflect.TypeFor[Config](), ""); err != nil {
		return nil, err
	}
	cfg.storagePathSet = checker.storagePathSet
	return cfg, nil
}

type keyChecker struct {
	format         string
	storagePathSet bool
}

func (c *keyChecker) checkKeys(value any, typ reflect.Type, prefix string) error {
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch v := value.(type) {
	case map[any]any:
		// YAML uses non-string keys for unquoted numbers.
		fields := make(map[string]any, len(v))
		for key, item := range v {
			fields[fmt.Sprint(key)] = item
		}
		return c.checkKeys(fields, typ, prefix)
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			child, err := c.fieldType(typ, key, prefix)
			if err != nil {
				return err
			}
			if err := c.checkKeys(v[key], child, prefix+redactURL(key)+"."); err != nil {
				return err
			}
		}
	case []any:
		if typ.Kind() != reflect.Slice {
			return nil
		}
		for i, item := range v {
			if err := c.checkKeys(item, typ.Elem(), fmt.Sprintf("%s[%d].", strings.TrimSuffix(prefix, "."), i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *keyChecker) fieldType(typ reflect.Type, key, prefix string) (reflect.Type, error) {
	if typ.Kind() == reflect.Map {
		return typ.Elem(), nil
	}
	if typ == reflect.TypeFor[RepositoryUpstreams]() {
		return repositoryKeyType(key), nil
	}
	if typ.Kind() != reflect.Struct {
		return nil, fmt.Errorf("unexpected object at %s", prefix)
	}
	var names []string
	for field := range typ.Fields() {
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get(c.format), ",")
		if name == key || (c.format == "json" && strings.EqualFold(name, key)) {
			if typ == reflect.TypeFor[StorageConfig]() && name == "path" {
				c.storagePathSet = true
			}
			return field.Type, nil
		}
		names = append(names, name)
	}
	const maxEdits = 2
	best, guess := maxEdits+1, ""
	for _, name := range names {
		if len(key) > len(name)+maxEdits || len(name) > len(key)+maxEdits {
			continue
		}
		if d := keyDistance(key, name); d < best {
			best, guess = d, name
		}
	}
	if guess != "" {
		return nil, fmt.Errorf("unknown configuration key %q, did you mean %q?", prefix+redactURL(key), guess)
	}
	return nil, fmt.Errorf("unknown configuration key %q", prefix+redactURL(key))
}

func keyDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 0; i < len(a); i++ {
		prev := row[0]
		row[0]++
		for j := 0; j < len(b); j++ {
			cost := prev
			if a[i] != b[j] {
				cost++
			}
			prev, row[j+1] = row[j+1], min(cost, row[j]+1, row[j+1]+1)
		}
	}
	return row[len(b)]
}

// UsesStoragePath reports whether a checked file explicitly sets storage.path.
func (c *Config) UsesStoragePath() bool { return c.storagePathSet }

// YAML type errors quote the input, which can include credentials.
func safeYAMLError(err error) error {
	var typeErr *yaml.TypeError
	if !errors.As(err, &typeErr) {
		return err
	}
	if len(typeErr.Errors) > 0 {
		line, _, ok := strings.Cut(typeErr.Errors[0], ":")
		if ok && strings.HasPrefix(line, "line ") {
			return fmt.Errorf("%s: invalid YAML value or duplicate key", line)
		}
	}
	return errors.New("invalid YAML value or duplicate key")
}
